package routing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/observability"
)

// =============================================================================
// RoutingEngine — implementa domain.RoutingEngine.
//
// Integra LRUStore + AffinityStore + KeyRepo (via portas) e, opcionalmente, a
// QuotaView para resolver a chave ideal para uma requisição, considerando:
//
//  1. Afinidade de cache de contexto (X-Conversation-ID preferido, hash fallback).
//  2. Sessão nova: maior folga na leitura fresca da cota real (RF-16), com o
//     LRU como desempate e como plano B.
//  3. LRU (least-recently-used) entre as chaves habilitadas do provider.
//  4. Lazy reativação de chaves auto_disabled cujo disabled_until passou.
//  5. Exclusão de chaves já tentadas (failover chain).
//
// Decisões:
//   - DecryptedValue é populado pelo decryptor injetado (Identity dev, AES-GCM prod).
//   - Afinidade é best-effort: se a chave alvo não está mais utilizável ou foi
//     excluída (já tentada neste request), cai para a escolha de sessão nova.
//   - Afinidade vence a cota: sessão existente continua na chave lembrada mesmo
//     se a leitura a dá como cheia — o cache de contexto precisa ser mantido.
//   - Cota nunca recusa: sem leitura fresca, ou com todas as candidatas cheias,
//     a escolha é a de antes (LRU). A view é consultada só em memória (sem I/O).
//   - Recusa de concorrência (issue #66, RF-20; #67, RF-21) não é erro da
//     chave: o engine marca a chave como OCUPADA no SlotLimiter (em-voo,
//     recusa original e filas de espera vivem lá) e ela fica fora da escolha
//     de sessão nova — mesma mecânica das cheias — até a vaga abrir; a
//     afinidade não é afetada (ADR-0020: afinidade não migra por ocupação).
//   - LRU é heurística pura (não persistida); o store in-memory cuida do ranking.
// =============================================================================

// quotaTieEpsilon é a diferença máxima (em pontos percentuais de folga) para
// duas candidatas contarem como empate e o desempate ir para o LRU. A
// comparação ganha uma folga mínima (quotaTieNoise) para o ruído de ponto
// flutuante não transformar um empate nominal em "folga maior".
const (
	quotaTieEpsilon = 0.01
	quotaTieNoise   = 1e-9
)

// EngineDeps Porta mínima dos repositórios necessários ao engine.
// Permite mock em testes.
type EngineDeps interface {
	// GetActiveProviderForModel retorna o provider ativo que oferece o model.
	GetActiveProviderForModel(ctx context.Context, orgID domain.OrganizationID, model string) (*domain.Provider, error)
	// ListUsableByProvider retorna chaves habilitadas do provider.
	ListUsableByProvider(ctx context.Context, orgID domain.OrganizationID, providerID domain.ID) ([]domain.ProviderKey, error)
	// ReactivateExpiredKeys faz UPDATE+RETURNING das chaves auto_disabled cujo
	// disabled_until <= now. Retorna os IDs reativados (para notificar LRUStore).
	ReactivateExpiredKeys(ctx context.Context, orgID domain.OrganizationID, now time.Time) ([]domain.ID, error)
}

// RoutingEngine implementa domain.RoutingEngine.
type RoutingEngine struct {
	deps        EngineDeps
	decryptor   domain.KeyDecryptor
	lru         domain.LRUStore
	affinity    domain.AffinityStore
	autoDisable *AutoDisableManager
	logger      *slog.Logger
	now         func() time.Time
	// auditor registra reativações lazy no audit_log (issue #19). nil-safe.
	auditor KeyTransitionAuditor
	// quotaView orienta a escolha de chave para sessão nova pela folga real do
	// plano (RF-16). nil = comportamento desligado (só LRU). Configurada uma
	// vez no boot (SetQuotaView), antes de o motor receber requisições.
	quotaView    domain.QuotaView
	quotaSkipPct float64       // percentual usado a partir do qual a chave é "cheia"
	quotaMaxAge  time.Duration // idade máxima de uma leitura reaproveitada

	// Ocupação por chave (issue #66 → #67, RF-21): em-voo, saturação reativa
	// e filas de espera vivem no SlotLimiter — a MESMA instância do chain
	// (WithSlotLimiter). Sem instância injetada o engine mantém uma própria,
	// só para a ocupação: sem Acquire o em-voo é sempre 0, a ocupação vale
	// pelo hold e expira — exatamente o resfriamento curto da #66. Estado em
	// processo — perde-se no restart, como o contador de erros.
	// concurrencyCooldown é o hold da ocupação (relógio injetado); <= 0
	// desliga a ocupação (a não-penalização continua). Fixado no boot.
	slots               domain.SlotLimiter
	concurrencyCooldown time.Duration
}

// EngineOption configura o RoutingEngine no construtor.
type EngineOption func(*RoutingEngine)

// WithEngineLogger sobrescreve o logger default.
func WithEngineLogger(l *slog.Logger) EngineOption {
	return func(e *RoutingEngine) { e.logger = l }
}

// WithEngineClock injeta um clock (testes determinísticos).
func WithEngineClock(now func() time.Time) EngineOption {
	return func(e *RoutingEngine) { e.now = now }
}

// WithConcurrencyCooldown define o hold da ocupação de uma chave recusada por
// limite de requisições simultâneas (issue #66, RF-20; #67, RF-21): quanto
// tempo ela fica fora da escolha de sessão nova sem sinal de vaga — e o
// intervalo da sondagem da fila de espera. <= 0 desliga a ocupação (a recusa
// continua sem penalizar a chave; com a fila ligada, o chain segue pelo
// failover como na #66, pois sem hold não há espera possível). Deve ser
// fixado no boot, antes de o motor receber requisições.
func WithConcurrencyCooldown(d time.Duration) EngineOption {
	return func(e *RoutingEngine) {
		if d > 0 {
			e.concurrencyCooldown = d
		}
	}
}

// WithSlotLimiter injeta o KeySlots compartilhado com o FailoverChain — o
// mesmo estado de em-voo e ocupação para a escolha de sessão nova e para a
// fila de espera (RF-21, issue #67). Sem ele o engine usa um KeySlots
// próprio (só a ocupação; nada conta em-voo).
func WithSlotLimiter(s domain.SlotLimiter) EngineOption {
	return func(e *RoutingEngine) { e.slots = s }
}

// SetTransitionAuditor injeta o auditor de transições (issue #19). Opcional
// (nil-safe): usado para auditar a reativação lazy (ReactivateExpiredKeys).
func (e *RoutingEngine) SetTransitionAuditor(a KeyTransitionAuditor) {
	e.auditor = a
}

// SetQuotaView habilita a escolha de chave pela folga real do plano (RF-16)
// para sessões novas. view nil desliga o comportamento (default do engine).
//
//   - skipUsedPct: percentual usado a partir do qual a chave é tratada como
//     cheia e fica fora da escolha (50..100; validado na config).
//   - maxAge: idade máxima de uma leitura reaproveitada, medida no relógio
//     injetado do engine (WithEngineClock).
//
// A escolha só consulta a view em memória — nunca faz I/O nem retorna erro
// por causa da leitura: sem leitura fresca, ou com todas as candidatas
// cheias, o motor cai no LRU de antes. Afinidade não é afetada: sessão
// existente continua na chave lembrada mesmo que a leitura a dê como cheia.
func (e *RoutingEngine) SetQuotaView(view domain.QuotaView, skipUsedPct float64, maxAge time.Duration) {
	e.quotaView = view
	e.quotaSkipPct = skipUsedPct
	e.quotaMaxAge = maxAge
}

// NewRoutingEngine cria o engine com todos os adapters.
//
// autoDisable pode ser nil (caso não se queira tracking de erros — útil em
// testes isolados de LRU/afinidade).
func NewRoutingEngine(
	deps EngineDeps,
	decryptor domain.KeyDecryptor,
	lru domain.LRUStore,
	affinity domain.AffinityStore,
	autoDisable *AutoDisableManager,
	logger *slog.Logger,
	opts ...EngineOption,
) *RoutingEngine {
	e := &RoutingEngine{
		deps:        deps,
		decryptor:   decryptor,
		lru:         lru,
		affinity:    affinity,
		autoDisable: autoDisable,
		logger:      logger,
		now:         time.Now,
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.slots == nil {
		// Ocupação própria, no mesmo relógio do motor (resfriamento da #66).
		e.slots = NewKeySlots(
			WithSlotsClock(func() time.Time { return e.now() }),
			WithSlotsLogger(e.logger),
		)
	}
	return e
}

// ResolveKey implementa domain.KeyResolver (forma simples, sem afinidade).
// Delega para ResolveKeyWithAffinity com conversationKey vazio e sem exclude.
// Útil para callers que não têm contexto de conversa.
func (e *RoutingEngine) ResolveKey(ctx context.Context, orgID domain.OrganizationID, model string) (*domain.KeyResolution, error) {
	return e.ResolveKeyWithAffinity(ctx, orgID, 0, model, "", nil)
}

// ResolveKeyWithAffinity implementa domain.RoutingEngine.
//
// Fluxo:
//  1. Lazy reativação: chama ReactivateExpiredKeys (UPDATE atômico das chaves
//     auto_disabled cujo disabled_until passou). Notifica LRUStore.
//  2. Resolve provider pelo model.
//  3. Se há conversationKey, tenta afinidade:
//     a. AffinityStore.Lookup(userID, conversationKey) → keyID alvo.
//     b. Se keyID alvo está na lista de chaves usable E não está em exclude → usa.
//     c. Senão (indisponível/excluída) → cai para a escolha de sessão nova.
//  4. Sessão nova, com a view de cota configurada: entre as chaves usable e
//     não excluídas, as que a leitura fresca dá como cheias ficam fora — como
//     ficam as ocupadas por concorrência (issue #66/#67), com ou sem view;
//     entre as demais, ganha a de maior folga (empate → LRU entre as
//     empatadas). Sem nenhuma leitura fresca (ou todas fora) → passo 5 puro.
//  5. LRU: ListUsableByProvider + PickLeastUsed(exclude ∪ cheias ∪ ocupadas).
//  6. Decrypt valor.
//
// Chave ocupada (RF-21): fora da escolha de sessão nova nos três caminhos; se
// TODAS as candidatas estão ocupadas, o filtro é ignorado ("nunca pior que
// hoje") e a resolução sai com Saturated = true — o chain sabe que deve
// esperar na fila do provedor. Afinidade ignora a ocupação (ADR-0020).
func (e *RoutingEngine) ResolveKeyWithAffinity(
	ctx context.Context,
	orgID domain.OrganizationID,
	userID domain.ID,
	model string,
	conversationKey string,
	exclude []domain.ID,
) (*domain.KeyResolution, error) {
	if model == "" {
		return nil, fmt.Errorf("routing engine: empty model")
	}
	now := e.now()

	// 1. Lazy reativação — best-effort (erros são logados mas não fatais).
	if e.deps != nil {
		if reactivated, err := e.deps.ReactivateExpiredKeys(ctx, orgID, now); err == nil {
			for _, kid := range reactivated {
				// Auditoria da reativação lazy (issue #19, RF-03).
				// Best-effort — não pode falhar a resolução por erro de audit.
				if e.auditor != nil {
					if aerr := e.auditor.AppendKeyTransition(ctx, orgID, kid, AuditActionReactivate,
						map[string]any{"source": "lazy"}); aerr != nil {
						e.logger.Debug("lazy reactivation audit failed", "key_id", kid, "err", aerr)
					}
				}
				// Precisamos do providerID para OnKeyReenabled. Como não temos
				// ele aqui, passamos 0 e o LRUStore trata por lookup interno.
				// Na implementação MemoryLRUStore, OnKeyReenabled recebe
				// providerID para inserir no map correto — vamos buscar via
				// ListUsableByProvider logo abaixo (a chave já estará 'enabled').
				// Para notificar corretamente o LRUStore, fazemos o Reenable
				// APÓS carregar a lista de chaves do provider.
				_ = kid
			}
		} else {
			e.logger.Debug("lazy reactivation skipped", "err", err)
		}
	}

	// 2. Provider que oferece este model.
	provider, err := e.deps.GetActiveProviderForModel(ctx, orgID, model)
	if err != nil {
		if errors.Is(err, domain.ErrModelNotFound) {
			return nil, domain.ErrModelNotFound
		}
		return nil, fmt.Errorf("routing engine: provider lookup: %w", err)
	}
	// O KeySlots aprende o slug do provedor para as métricas por provedor
	// (em memória; interface opcional do tipo concreto — a porta não muda).
	if labeller, ok := e.slots.(slotProviderLabeller); ok {
		labeller.NoteProvider(provider.ID, provider.Slug)
	}

	// 3. Lista de chaves usable.
	keys, err := e.deps.ListUsableByProvider(ctx, orgID, provider.ID)
	if err != nil {
		return nil, fmt.Errorf("routing engine: keys lookup: %w", err)
	}
	if len(keys) == 0 {
		return nil, domain.ErrNoKeysAvailable
	}

	// Constrói mapa keyID → ProviderKey + conjunto usable para lookup rápido.
	keyByID := make(map[domain.ID]*domain.ProviderKey, len(keys))
	usableIDs := make([]domain.ID, 0, len(keys))
	for i := range keys {
		k := &keys[i]
		keyByID[k.ID] = k
		usableIDs = append(usableIDs, k.ID)
		// Garante que a chave está no pool LRU (adiciona só se ausente, sem
		// resetar timestamp das já conhecidas — bug anterior: OnKeyReenabled
		// resetava TODAS as chaves a cada request, corrompendo o ranking).
		if e.lru != nil {
			_ = e.lru.EnsureCandidate(ctx, k.ID, provider.ID)
		}
	}

	// excludedSet para filtra rápido.
	excluded := make(map[domain.ID]struct{}, len(exclude))
	for _, id := range exclude {
		excluded[id] = struct{}{}
	}

	// 3. Tenta afinidade PRIMEIRO (se conversationKey presente). A leitura de
	//    cota NÃO participa aqui: sessão existente fica na chave lembrada.
	if conversationKey != "" && e.affinity != nil && userID != 0 {
		affKeyID, err := e.affinity.Lookup(ctx, userID, conversationKey)
		if err == nil && affKeyID != 0 {
			// Verifica se a chave alvo está usable e não foi excluída.
			if k, ok := keyByID[affKeyID]; ok {
				if _, isExcluded := excluded[affKeyID]; !isExcluded {
					// HIT de afinidade — usa esta chave.
					decrypted, derr := e.decryptor.Decrypt(ctx, *k)
					if derr != nil {
						return nil, fmt.Errorf("routing engine: affinity decrypt: %w", derr)
					}
					// Marca como usada no LRU (atualiza last_used_at).
					if e.lru != nil {
						_ = e.lru.MarkUsed(ctx, affKeyID)
					}
					e.logger.Info("CONTEXT CACHE HIT",
						"key_id", affKeyID,
						"source", conversationSource(conversationKey),
					)
					// Afinidade ignora a ocupação (ADR-0020): Saturated só
					// informa o chain, que espera a vaga nesta mesma chave.
					return newKeyResolution(provider, k, decrypted, true, e.isSaturated(affKeyID)), nil
				}
			}
			// A chave alvo foi desabilitada ou excluída — invalida afinidade e cai
			// para a escolha de sessão nova.
			_ = e.affinity.Invalidate(ctx, userID, conversationKey)
			e.logger.Debug("affinity stale, falling back to LRU", "key_id", affKeyID)
		}
	}

	// 4. Sessão nova: escolha pela folga (RF-16). Uma consulta em memória por
	//    candidata; sem view configurada não faz nada. Chaves ocupadas por
	//    concorrência entram como cheias (issue #66/#67).
	rank := e.rankCandidates(now, usableIDs, excluded)
	if pick, headroom, ok := e.pickByHeadroom(ctx, provider.ID, usableIDs, exclude, rank); ok {
		if k, usable := keyByID[pick]; usable {
			decrypted, derr := e.decryptor.Decrypt(ctx, *k)
			if derr != nil {
				return nil, fmt.Errorf("routing engine: quota decrypt: %w", derr)
			}
			// Marca como usada no LRU (atualiza last_used_at), como na afinidade.
			if e.lru != nil {
				_ = e.lru.MarkUsed(ctx, pick)
			}
			e.logger.Info("CONTEXT CACHE MISS",
				"key_id", pick,
				"reason", "quota",
				"affinity_skipped", conversationKey == "",
			)
			e.logger.Debug("quota-aware key selection",
				"key_id", pick,
				"headroom_pct", math.Round(headroom*100)/100,
				"skip_used_pct", e.quotaSkipPct,
				"full_skipped", len(rank.full),
			)
			return newKeyResolution(provider, k, decrypted, false, rank.isSaturated(pick)), nil
		}
	}

	// 5. LRU: PickLeastUsed com exclusões — e com as cheias e as ocupadas,
	//    quando o filtro está ativo e sobrou alguma aberta.
	lruExclude := exclude
	if len(rank.full) > 0 {
		lruExclude = make([]domain.ID, 0, len(exclude)+len(rank.full))
		lruExclude = append(lruExclude, exclude...)
		for id := range rank.full {
			lruExclude = append(lruExclude, id)
		}
	}
	if e.lru != nil {
		cand, err := e.lru.PickLeastUsed(ctx, provider.ID, lruExclude)
		if err == nil && cand != nil {
			// Verifica se ainda está usable (LRU pode ter entry stale).
			if k, ok := keyByID[cand.KeyID]; ok {
				if _, isExcluded := excluded[cand.KeyID]; !isExcluded {
					decrypted, derr := e.decryptor.Decrypt(ctx, *k)
					if derr != nil {
						return nil, fmt.Errorf("routing engine: LRU decrypt: %w", derr)
					}
					e.logger.Info("CONTEXT CACHE MISS",
						"key_id", cand.KeyID,
						"reason", "lru",
						"affinity_skipped", conversationKey == "",
					)
					return newKeyResolution(provider, k, decrypted, false, rank.isSaturated(cand.KeyID)), nil
				}
			}
			// LRU retornou chave que não está mais usable — notifica store.
			_ = e.lru.OnKeyDisabled(ctx, cand.KeyID)
		}
	}

	// 6. Fallback: primeira chave usable não excluída (nem cheia) — sem LRU
	//    ou LRU vazio.
	for _, id := range usableIDs {
		if _, isExcluded := excluded[id]; isExcluded {
			continue
		}
		if _, isFull := rank.full[id]; isFull {
			continue
		}
		k := keyByID[id]
		decrypted, derr := e.decryptor.Decrypt(ctx, *k)
		if derr != nil {
			return nil, fmt.Errorf("routing engine: fallback decrypt: %w", derr)
		}
		if e.lru != nil {
			_ = e.lru.MarkUsed(ctx, id)
		}
		return newKeyResolution(provider, k, decrypted, false, rank.isSaturated(id)), nil
	}

	// Todas foram excluídas → esgotou.
	return nil, domain.ErrNoKeysAvailable
}

// newKeyResolution monta a resolução com o teto de espera da chave (cópia de
// ProviderKey.ConcurrencyWaitCap — o chain não consulta o banco) e o estado
// de ocupação da escolha (RF-21, issue #67).
func newKeyResolution(provider *domain.Provider, k *domain.ProviderKey, decrypted []byte, viaAffinity, saturated bool) *domain.KeyResolution {
	return &domain.KeyResolution{
		Provider:           *provider,
		Key:                *k,
		DecryptedValue:     decrypted,
		ViaAffinity:        viaAffinity,
		Saturated:          saturated,
		ConcurrencyWaitCap: k.ConcurrencyWaitCap,
	}
}

// isSaturated reporta se a chave está ocupada agora (nil-safe: sem
// SlotLimiter, ninguém está).
func (e *RoutingEngine) isSaturated(keyID domain.ID) bool {
	if e.slots == nil {
		return false
	}
	return e.slots.IsSaturated(keyID)
}

// quotaRank é o resultado de classificar as candidatas de uma resolução para
// sessão nova. O zero value (sem view, sem ocupação) não filtra nada.
type quotaRank struct {
	// full são as chaves fora da escolha de sessão nova: ocupadas por
	// concorrência (issue #66/#67) ou cuja leitura fresca dá como cheias.
	// Ficam fora do LRU e do fallback final. nil quando o filtro está
	// desligado ou foi ignorado.
	full map[domain.ID]struct{}
	// headroom é a folga (100 − maior percentual usado) das candidatas abertas
	// com leitura fresca e percentual informado — as únicas que concorrem na
	// escolha pela folga.
	headroom map[domain.ID]float64
	// saturated são as candidatas ocupadas AGORA (RF-21) — nunca ignorada:
	// com todas ocupadas o filtro das cheias é ignorado e a escolha do LRU
	// pode recair sobre uma delas; a resolução então sai com Saturated = true.
	saturated map[domain.ID]struct{}
}

// isSaturated reporta se a chave escolhida está entre as ocupadas.
func (r quotaRank) isSaturated(id domain.ID) bool {
	_, ok := r.saturated[id]
	return ok
}

// rankCandidates classifica as candidatas utilizáveis e não excluídas de
// uma SESSÃO NOVA — uma consulta em memória por candidata, sem I/O — por dois
// filtros que saem da escolha da mesma maneira (via rank.full):
//
//   - Ocupação por concorrência (issue #66/#67): chave recusada pelo provedor
//     por limite de requisições simultâneas, ainda ocupada (a vaga não abriu
//     e, para cliente externo, o hold não expirou). Vale com ou sem QuotaView.
//   - Leitura FRESCA da QuotaView: leitura ausente, velha (além de
//     quotaMaxAge) ou sem percentual não classifica a chave — ela nem fica
//     fora nem é preferida. Leitura com alguma janela em percentual usado >=
//     quotaSkipPct → cheia. As demais abertas com percentual → folga para a
//     escolha.
//
// Se TODAS as candidatas estão fora (por qualquer um dos filtros), o filtro
// é ignorado (full = nil): o pool nunca recusa nem degrada um pedido — nunca
// pior que hoje. rank.saturated segue preenchido para a resolução marcar a
// escolha (Saturated = true) e o chain esperar na fila do provedor.
func (e *RoutingEngine) rankCandidates(now time.Time, usableIDs []domain.ID, excluded map[domain.ID]struct{}) quotaRank {
	var r quotaRank
	saturated := e.saturatedCandidates(usableIDs, excluded)
	if e.quotaView == nil && len(saturated) == 0 {
		return r
	}
	r.saturated = saturated
	candidates := 0
	for _, id := range usableIDs {
		if _, isExcluded := excluded[id]; isExcluded {
			continue
		}
		candidates++
		if _, isOccupied := saturated[id]; isOccupied {
			if r.full == nil {
				r.full = make(map[domain.ID]struct{})
			}
			r.full[id] = struct{}{}
			continue
		}
		if e.quotaView == nil {
			continue
		}
		snap, ok := e.quotaView.Get(id)
		if !ok || !snap.IsFresh(now, e.quotaMaxAge) {
			continue
		}
		used := snap.MaxUsedPct()
		if used == nil {
			continue
		}
		if *used >= e.quotaSkipPct {
			if r.full == nil {
				r.full = make(map[domain.ID]struct{})
			}
			r.full[id] = struct{}{}
			continue
		}
		if r.headroom == nil {
			r.headroom = make(map[domain.ID]float64)
		}
		r.headroom[id] = *snap.HeadroomPct()
	}
	if candidates > 0 && len(r.full) == candidates {
		r.full = nil
	}
	return r
}

// saturatedCandidates devolve as candidatas utilizáveis e não excluídas que
// estão ocupadas por concorrência agora (SlotLimiter.IsSaturated — leitura em
// memória, nil-safe). Nil quando nenhuma.
func (e *RoutingEngine) saturatedCandidates(usableIDs []domain.ID, excluded map[domain.ID]struct{}) map[domain.ID]struct{} {
	if e.slots == nil {
		return nil
	}
	var saturated map[domain.ID]struct{}
	for _, id := range usableIDs {
		if _, isExcluded := excluded[id]; isExcluded {
			continue
		}
		if !e.slots.IsSaturated(id) {
			continue
		}
		if saturated == nil {
			saturated = make(map[domain.ID]struct{})
		}
		saturated[id] = struct{}{}
	}
	return saturated
}

// pickByHeadroom devolve a candidata aberta com a maior folga no ranking.
// Empates até quotaTieEpsilon pontos percentuais são desempatados pelo LRU
// entre as empatadas: PickLeastUsed recebe exclude ∪ tudo o que não está
// empatado (já tentadas, cheias e abertas de menor folga). ok=false quando
// não há candidata elegível — aí o caller segue para o LRU de antes.
func (e *RoutingEngine) pickByHeadroom(
	ctx context.Context,
	providerID domain.ID,
	usableIDs []domain.ID,
	exclude []domain.ID,
	rank quotaRank,
) (pick domain.ID, headroom float64, ok bool) {
	if len(rank.headroom) == 0 {
		return 0, 0, false
	}
	best := -1.0
	for _, h := range rank.headroom {
		if h > best {
			best = h
		}
	}
	// tied preserva a ordem de usableIDs (determinística sem LRU).
	var tied []domain.ID
	for _, id := range usableIDs {
		if h, found := rank.headroom[id]; found && best-h <= quotaTieEpsilon+quotaTieNoise {
			tied = append(tied, id)
		}
	}
	if len(tied) == 1 || e.lru == nil {
		return tied[0], rank.headroom[tied[0]], true
	}
	tiedSet := make(map[domain.ID]struct{}, len(tied))
	for _, id := range tied {
		tiedSet[id] = struct{}{}
	}
	lruExclude := make([]domain.ID, 0, len(exclude)+len(usableIDs)-len(tied))
	lruExclude = append(lruExclude, exclude...)
	for _, id := range usableIDs {
		if _, isTied := tiedSet[id]; !isTied {
			lruExclude = append(lruExclude, id)
		}
	}
	cand, err := e.lru.PickLeastUsed(ctx, providerID, lruExclude)
	if err != nil || cand == nil {
		return 0, 0, false
	}
	// Um store fora do contrato pode devolver chave que não está empatada:
	// ignora e deixa o caller cair para o LRU de antes.
	h, found := rank.headroom[cand.KeyID]
	if !found {
		return 0, 0, false
	}
	return cand.KeyID, h, true
}

// OnKeySucceeded implementa domain.RoutingEngine.
// Atualiza afinidade (Remember) + LRU (MarkUsed) + reseta contador auto-disable.
func (e *RoutingEngine) OnKeySucceeded(
	ctx context.Context,
	orgID domain.OrganizationID,
	userID domain.ID,
	conversationKey string,
	keyID domain.ID,
	messageCount int,
) error {
	if e.lru != nil {
		_ = e.lru.MarkUsed(ctx, keyID)
	}
	// Só registra afinidade se há conversationKey (continuidade estabelecida).
	if conversationKey != "" && e.affinity != nil && userID != 0 {
		_ = e.affinity.Remember(ctx, userID, conversationKey, keyID, messageCount)
	}
	if e.autoDisable != nil {
		e.autoDisable.ResetCounter(orgID, keyID)
	}
	return nil
}

// OnKeyFailed implementa domain.RoutingEngine.
// Registra erro no AutoDisableManager (que pode disparar transição para
// auto_disabled se threshold atingido).
func (e *RoutingEngine) OnKeyFailed(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	providerID domain.ID,
	providerSlug string,
	statusCode int,
	errBody []byte,
) error {
	if e.autoDisable == nil {
		return nil
	}
	return e.autoDisable.RecordError(ctx, orgID, keyID, providerID, providerSlug, statusCode, errBody)
}

// OnKeyConcurrencyRefused implementa domain.RoutingEngine (issue #66, RF-20;
// #67, RF-21).
//
// Chamado pelo chain no lugar de OnKeyFailed quando o provedor recusa a
// requisição por limite de requisições simultâneas. Nunca toca o
// AutoDisableManager: a chave não conta erro nem entra na espera progressiva.
// No lugar:
//
//   - conta a recusa em aipp_key_concurrency_refusals_total{provider} — TODA
//     recusa, não só a borda;
//   - marca a chave como OCUPADA no SlotLimiter (MarkSaturated com o em-voo
//     no momento da recusa e a recusa original; hold = ConcurrencyCooldown) —
//     sessões novas ficam longe dela até a vaga abrir; a afinidade não olha
//     a ocupação (o chain espera nela); uma nova recusa dentro da ocupação
//     só a prorroga;
//   - audita NA BORDA — só quando a chave entra em ocupação; repetição
//     dentro dela não gera linha — com provider_key.cooldown e a mensagem
//     upstream sanitizada (best-effort, como as outras auditorias).
//
// Ocupação desligada (ConcurrencyCooldown <= 0): conta a métrica e nada
// mais — a não-penalização continua valendo.
func (e *RoutingEngine) OnKeyConcurrencyRefused(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	providerID domain.ID,
	providerSlug string,
	statusCode int,
	errBody []byte,
) error {
	observability.IncKeyConcurrencyRefusal(providerSlug)
	if e.concurrencyCooldown <= 0 || e.slots == nil {
		return nil
	}
	// O nível é o em-voo DEPOIS da liberação da recusada (o chain libera
	// antes): são as nossas requisições que o provedor ainda conta.
	if !e.slots.MarkSaturated(keyID, providerID, e.slots.Inflight(keyID), statusCode, errBody, e.concurrencyCooldown) {
		// Já ocupada: métrica contada, sem nova linha de auditoria.
		return nil
	}
	// Log estruturado com key_id apenas — nunca o corpo upstream nem a chave.
	e.logger.Debug("key entered concurrency cooldown",
		"key_id", keyID,
		"provider_slug", providerSlug,
		"status_code", statusCode,
		"cooldown", e.concurrencyCooldown.String(),
	)
	e.auditCooldown(ctx, orgID, keyID, providerSlug, statusCode, errBody)
	return nil
}

// auditCooldown registra a entrada em resfriamento no audit_log (issue #66):
// motivo, gatilho, status, camada `concurrency` e a mensagem upstream
// sanitizada (SanitizeUpstreamMessage — nunca a chave de API). Best-effort:
// falha não pode derrubar o request.
func (e *RoutingEngine) auditCooldown(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	providerSlug string,
	statusCode int,
	errBody []byte,
) {
	if e.auditor == nil {
		return
	}
	meta := map[string]any{
		"reason":        "rate_limited",
		"trigger":       "concurrency_limit",
		"status_code":   statusCode,
		"provider_slug": providerSlug,
		"limit_layer":   LimitLayerConcurrency,
		"error_message": SanitizeUpstreamMessage(errBody),
		"cooldown":      e.concurrencyCooldown.String(),
	}
	if err := e.auditor.AppendKeyTransition(ctx, orgID, keyID, AuditActionCooldown, meta); err != nil {
		e.logger.Warn("concurrency cooldown audit append failed", "key_id", keyID, "err", err)
	}
}

// conversationSource extrai a origem do conversationKey ("header" vs "hash")
// para logging. NUNCA loga o conteúdo do hash. Prefixos: "id:" (header
// X-Session-Id/X-Conversation-ID) ou "h:" (hash do prefixo das mensagens).
func conversationSource(conversationKey string) string {
	if len(conversationKey) >= 3 && conversationKey[0] == 'i' && conversationKey[1] == 'd' && conversationKey[2] == ':' {
		return "header"
	}
	if len(conversationKey) >= 2 && conversationKey[0] == 'h' && conversationKey[1] == ':' {
		return "hash"
	}
	return "unknown"
}
