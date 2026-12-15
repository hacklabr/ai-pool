package domain

import (
	"context"
	"time"
)

// =============================================================================
// Store Interfaces (Ports) — T2 da especificação.
//
// Estas interfaces abstraem os componentes de estado para permitir a troca de
// memoryStore (MVP, Opção A, 1 réplica) por RedisStore no futuro (Opção B,
// ≥2 réplicas) sem tocar no hot path do proxy.
//
// Consenso da fase de discussão (spec §3.1.3):
//   - MVP: apenas memoryStore implementada. NÃO importar go-redis.
//   - Gatilhos para migrar a Opção B: SLA duro, RPS>50/s, quotas distribuídas,
//     ou multi-tenancy real.
// =============================================================================

// KeyCandidate é uma chave elegível para atendimento de uma requisição.
// Retornado por LRUStore e AffinityStore.
type KeyCandidate struct {
	KeyID      ID
	ProviderID ID
	// DecryptedValue é o segredo desencriptado em memória APENAS durante a
	// requisição (deve ser zeroizado após uso). Providers da store nunca
	// armazenam este valor — quem o popula é o repositório de chaves.
	DecryptedValue []byte
	UserAgent      *string
}

// LRUStore mantém o ranking "least recently used" de chaves por provedor.
//
// Heurística pura (não persistida). Em 1 réplica o estado é consistente.
// Concorrência: a implementação deve ser thread-safe (mutex ou sync.Map).
//
// Spec §3.2.2: o last_used_at é atualizado NO MOMENTO DA SELEÇÃO (antes da
// chamada ao upstream) para que requisições simultâneas vejam a próxima chave
// menos recente. Races benignos (duas reqs pegando a mesma chave) são aceitos.
type LRUStore interface {
	// PickLeastUsed retorna a chave menos usada recentemente entre as chaves
	// elegíveis (active e não em cooldown) do provider, excluindo as em `exclude`.
	// Atualiza last_used_at=now para a chave escolhida. Retorna ErrNoKeysAvailable
	// se não há candidatas.
	PickLeastUsed(ctx context.Context, providerID ID, exclude []ID) (*KeyCandidate, error)

	// MarkUsed atualiza o last_used_at de uma chave (usado após sucesso ou em
	// seleções via afinidade). Idempotente.
	MarkUsed(ctx context.Context, keyID ID) error

	// OnKeyDisabled notifica o store que uma chave saiu do pool (auto-disable).
	// O store remove-a das candidatas LRU até ser reativada.
	OnKeyDisabled(ctx context.Context, keyID ID) error

	// OnKeyReenabled notifica que a chave voltou ao pool.
	OnKeyReenabled(ctx context.Context, keyID ID, providerID ID) error

	// EnsureCandidate garante que a chave está no pool de candidatas do LRU,
	// adicionando-a com last_used_at=zero (candidata a ser pickada primeiro) SOMENTE
	// se ainda não estiver presente. NÃO reseta o timestamp de chaves já conhecidas
	// (diferente de OnKeyReenabled). Usado para incluir chaves cadastradas após o
	// boot sem corromper o ranking LRU das existentes.
	EnsureCandidate(ctx context.Context, keyID ID, providerID ID) error
}

// AffinityStore mantém o mapeamento (usuário, conversa) → chave para aproveitar
// cache de contexto do LLM no provedor (diferencial do produto, spec §3.2.2).
//
// Mecanismo duplo:
//   - Primário: X-Conversation-ID (header opt-in do cliente).
//   - Fallback: hash SHA-256 (128 bits) do prefixo normalizado das mensagens.
//
// Continuidade = array anterior é PREFIXO ESTRITO do atual (n > k). Arrays
// idênticos (n == k) NÃO são continuidade (é repetição).
//
// Store POR USUÁRIO (sem colisão cross-user). TTL 30min. LRU eviction.
// Best-effort: se a chave alvo está em cooldown, cai para LRUStore.
// Segurança: o hash NUNCA aparece em logs/métricas; não persistir fingerprint.
type AffinityStore interface {
	// Lookup tenta resolver a chave de afinidade para (userID, conversationKey).
	// conversationKey é o ID explícito (X-Conversation-ID) OU o hash do prefixo.
	// Retorna ErrNoAffinity se não há entrada ou a chave alvo está indisponível.
	Lookup(ctx context.Context, userID ID, conversationKey string) (keyID ID, err error)

	// Remember registra a chave usada para (userID, conversationKey) após sucesso.
	// Renova o TTL da entrada. Atualiza o prefix_hash corrente para a próxima req.
	Remember(ctx context.Context, userID ID, conversationKey string, keyID ID, messageCount int) error

	// Invalidate remove a entrada de afinidade (ex.: chave foi desabilitada).
	Invalidate(ctx context.Context, userID ID, conversationKey string) error
}

// =============================================================================
// Vaga por chave e fila de espera (RF-21, issue #67, ADR-0020).
//
// Os planos Z.ai GLM Coding e Kimi Code limitam quantas requisições ficam em
// curso ao mesmo tempo na conta. O pool não configura esse número (é
// desconhecido e volátil): a ocupação é REATIVA — o provedor recusa por
// concorrência, o pool marca a chave como ocupada e obedece, contando em
// memória as requisições em curso por chave para saber quando a vaga abre.
// Requisição com afinidade espera a vaga NA PRÓPRIA chave (não migra: o cache
// de contexto vale mais); sessão nova escolhe entre chaves não-ocupadas e, com
// todas ocupadas, espera na fila "qualquer chave" do provedor. A espera tem
// teto (por chave, default global) e, ao estourar, o cliente recebe a recusa
// ORIGINAL do provedor. Tudo em memória — nenhuma chamada de rede ou banco
// entra na escolha, na ocupação nem na espera (ADR-0004).
// =============================================================================

// SlotLimiter controla a ocupação de cada chave: requisições em curso,
// saturação reativa e filas de espera. Implementação: routing.KeySlots (em
// processo, 1 réplica — ADR-0001). Thread-safe.
type SlotLimiter interface {
	// Acquire registra a requisição como em curso na chave e devolve a função
	// de liberação (chamar EXATAMENTE uma vez, em toda saída da tentativa —
	// sucesso, erro, cancelamento, stream encerrado ou interrompido). Se a
	// chave está ocupada, bloqueia até: (a) uma vaga abrir (liberação na
	// chave), (b) a sondagem periódica, (c) o teto de espera waitCap (<= 0:
	// não espera), ou (d) o contexto acabar. waited é quanto esperou.
	//
	// Erros: *WaitExhaustedError (errors.Is ErrKeyWaitExhausted) no teto —
	// carrega a recusa original guardada da chave; ctx.Err() SEM wrap.
	Acquire(ctx context.Context, keyID, providerID ID, waitCap time.Duration) (release func(), waited time.Duration, err error)

	// MarkSaturated marca a chave como ocupada a partir de uma recusa de
	// concorrência do provedor: level é o em-voo no momento da recusa (a
	// ocupação termina quando cai abaixo dele), statusCode/body é a recusa
	// ORIGINAL (corpo até 4 KB, guardado para o repasse ao estourar o teto)
	// e hold é quanto tempo a ocupação vale sem sinal de vaga — também o
	// intervalo da sondagem (<= 0: não ocupa, só registra). Devolve true
	// quando a chave ENTROU em ocupação agora (borda, para a auditoria);
	// recusa repetida dentro da ocupação só a prorroga.
	MarkSaturated(keyID, providerID ID, level int, statusCode int, body []byte, hold time.Duration) bool

	// IsSaturated reporta se a chave está ocupada agora — leitura para o
	// motor (sessão nova fica longe dela) e para o painel.
	IsSaturated(keyID ID) bool

	// Inflight é o número de requisições em curso na chave.
	Inflight(keyID ID) int

	// Waiters é o número de requisições esperando vaga na fila da chave.
	Waiters(keyID ID) int

	// WaitAny espera uma vaga em qualquer chave do provedor (fila "qualquer
	// chave", para sessão nova com todas ocupadas) até uma liberação, a
	// re-resolução periódica, o teto waitCap (<= 0: não espera) ou o fim do
	// contexto. Mesmos erros de Acquire (a recusa carregada no teto é a mais
	// recente do provedor).
	WaitAny(ctx context.Context, providerID ID, waitCap time.Duration) error
}

// KeyOccupancyView é a vista SOMENTE-LEITURA da ocupação das chaves, consumida
// pelo painel admin (selo "ocupada", "N em curso · M na fila"). Satisfeita
// pelo mesmo KeySlots do SlotLimiter; injetada por setter nil-safe.
type KeyOccupancyView interface {
	Inflight(keyID ID) int
	IsSaturated(keyID ID) bool
	Waiters(keyID ID) int
}

// ErrKeyWaitExhausted é devolvido por SlotLimiter.Acquire/WaitAny quando o
// teto de espera estoura com a chave ainda ocupada. O erro concreto é
// *WaitExhaustedError, que carrega a recusa original do provedor.
var ErrKeyWaitExhausted = &sentinelError{"key wait cap exhausted"}

// WaitExhaustedError é o erro do teto de espera: a chave continuou ocupada
// até o fim do teto. Carrega a recusa ORIGINAL guardada para a chave (status
// e corpo até 4 KB) para o chain repassá-la ao cliente — nunca um erro
// inventado pelo pool, nunca migração (ADR-0020). errors.Is(err,
// ErrKeyWaitExhausted) é true via Unwrap.
type WaitExhaustedError struct {
	KeyID      ID
	StatusCode int
	Body       []byte
}

func (e *WaitExhaustedError) Error() string {
	return ErrKeyWaitExhausted.Error() + " (key still saturated)"
}

// Unwrap faz errors.Is(err, ErrKeyWaitExhausted) funcionar.
func (e *WaitExhaustedError) Unwrap() error { return ErrKeyWaitExhausted }

// ConversationKey deriva o conversationKey apropriado para uma requisição.
// Esta função é utilitária (não interface) usada por quem orquestra afinidade.
// ConversationID explícito tem prioridade sobre hash de prefixo.
type ConversationResolver interface {
	// Resolve retorna o conversationKey (ou "" se não for possível estabelecer
	// continuidade, ex.: primeira mensagem sem ID).
	Resolve(conversationID string, normalizedPrefixHash string) string
}

// RateLimiter implementa token bucket por escopo (usuário ou token).
//
// MVP: in-memory (golang.org/x/time/rate). Spec §3.2.5.
// Permite burst controlado + média sustentada. Em caso de excesso, retorna
// ErrRateLimited com RetryAfter para o header HTTP 429.
type RateLimiter interface {
	// Allow checa e consome 1 token do bucket do escopo. Retorna allowed=false
	// e retryAfter > 0 se excedido. A implementação é responsável pela refill
	// preguiçosa.
	Allow(ctx context.Context, scope string) (allowed bool, retryAfter time.Duration, err error)

	// SetLimit configura a capacidade (burst) e taxa de reposição para um escopo.
	// Escopos sem configuração usam os defaults do sistema.
	SetLimit(ctx context.Context, scope string, burst int, ratePerMinute int) error
}

// TokenValidator valida tokens sk-aipp-... (DB hit por request, sem cache positivo).
//
// Consenso (spec §3.3.3, "D4" do Security Architect): MVP faz DB hit por request
// para garantir revogação instantânea e determinística ao desabilitar usuário.
// A interface abstrai para permitir RedisValidator futuro (se profiling justificar).
type TokenValidator interface {
	// Validate recebe o token completo sk-aipp-... e retorna o usuário dono
	// se válido, ou erro apropriado (ErrTokenInvalid/ErrTokenRevoked/ErrTokenExpired).
	// A implementação DB faz:
	//   1. Parse do formato sk-aipp-[key_id]-[secret].
	//   2. SELECT ... WHERE key_id = ? AND status='active'.
	//   3. hmac.Equal(token_hmac, hmacSHA256(secret, pepper)) — constant-time.
	//   4. Check user.Status == active (revogação imediata).
	Validate(ctx context.Context, rawToken string) (*User, *APIToken, error)
}

// =============================================================================
// Erros canônicos do domínio. São comparáveis com errors.Is.
// =============================================================================

// Sentinel errors. Definidos como valores (não tipos) para uso com errors.Is.
type sentinelError struct{ msg string }

func (e *sentinelError) Error() string { return e.msg }

// ErrNoKeysAvailable é retornado por LRUStore quando não há chaves elegíveis.
// O orquestrador de failover interpreta isto como "esgotou chaves do provider".
var ErrNoKeysAvailable = &sentinelError{"no keys available for provider"}

// ErrNoAffinity é retornado por AffinityStore quando não há entrada casando.
// Não é erro fatal — apenas sinaliza "use LRUStore".
var ErrNoAffinity = &sentinelError{"no affinity entry"}

// ErrRateLimited é retornado por RateLimiter quando o limite foi excedido.
// O caller deve incluir Retry-After na resposta 429.
var ErrRateLimited = &sentinelError{"rate limit exceeded"}

// ErrTokenInvalid formato inválido ou lookup vazio.
var ErrTokenInvalid = &sentinelError{"invalid api token"}

// ErrTokenRevoked token ativo no formato mas revogado/desabilitado.
var ErrTokenRevoked = &sentinelError{"token revoked or user disabled"}

// ErrTokenExpired token expirado.
var ErrTokenExpired = &sentinelError{"token expired"}
