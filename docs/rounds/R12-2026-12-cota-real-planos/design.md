# Desenho técnico — round R12 — Cota real dos planos

> Class: RECORD · Épico #38 · Issues #39 #40 #41 #42 · Escrito em 2026-12-14.
> Lê-se com `scope.md` (o que) — este documento é o COMO e o contrato entre as
> quatro issues. Proposta de ADR: `docs/reference/decisions/0019-cota-real-no-roteamento.md`.

## 1. Resumo para quem não é do código

O pool passa a perguntar ao provedor quanto de cada plano já foi usado, com a
mesma chave que já guarda. Essa leitura alimenta quatro comportamentos:

1. **Painel** — o cartão de cada chave mostra a cota real (janelas de 5h,
   semanal e mensal, percentual, quando renova, nome do plano).
2. **Desbloqueio** — uma chave que bateu no limite volta exactly na data que o
   provedor informa, em vez de "acordar às cegas".
3. **Escolha de chave** — conversa nova vai para a chave com mais espaço;
   conversa em andamento continua na mesma chave, sempre.
4. **Desativação antecipada** — uma leitura periódica tira do pool a chave cuja
   janela estourou, antes de ela causar erros.

Nada disso substitui o que existe: cada comportamento novo tem o atual como
plano B e um interruptor de configuração. Não há mudança de banco de dados.

## 2. Viabilidade (avaliação de 2026-12-14)

**Aprovada, com uma ressalva que vira critério de aceite.**

- Os endpoints existem e respondem a partir do ambiente de desenvolvimento
  (sonda sem credencial, 2026-12-11):
  - `GET https://api.z.ai/api/monitor/usage/quota/limit` → HTTP 200 com
    envelope `{"code":1001,"msg":"Authentication parameter not received in
    Header, unable to authenticate","success":false}`.
  - `GET https://api.kimi.com/coding/v1/usages` → HTTP 401 com
    `{"error":{"message":"Invalid Authentication","type":"invalid_authentication_error"}}`.
- **Ressalva:** os endpoints **não são documentados** e não houve amostra
  autenticada até o fechamento deste desenho. O formato tratado é o do código
  de referência do openchamber (incluindo os dois formatos conhecidos da
  Kimi). A conferência ao vivo contra o painel de cada provedor é critério de
  aceite de #39 e do épico #38; formato desconhecido vira erro explícito,
  nunca número inventado.
- Nenhuma migration: só leitura de colunas existentes e um `UPDATE` novo.
- Nenhum ponto pendente da triagem (os dois pendências técnicas — contrato de
  dados e decisão duradoura — fecham neste documento e no ADR-0019).

## 3. Encaixe na arquitetura atual e impacto

| Área | Decisão anterior | Esta rodada | Risco de regressão |
|---|---|---|---|
| Hot path (ADR-0004) | afinidade → LRU, só memória | **sem I/O novo**: a escolha consulta um mapa em memória (§5.3); ramo novo só depois de erro de afinidade | baixo — coberto por testes do motor + interruptor `AIPP_QUOTA_SELECT_ENABLED` |
| Erro → auto-desativação (RF-03) | data = texto do erro ou espera progressiva | fluxo síncrono **inalterado**; a leitura da API roda fora do request (§5.2) | baixo — interruptor `AIPP_QUOTA_UNLOCK_ENABLED` |
| Painel (ADR-0011) | página de chaves renderizada de uma vez | um trecho de tela por chave, carregado sob demanda (§5.1) | baixo — o restante da página não muda |
| Tarefas periódicas (ADR-0015) | `modelsync`, `rollup`, reativação | mais uma tarefa in-process no mesmo padrão (§5.4) | baixo — `AIPP_QUOTA_POLL_INTERVAL=0` desliga |
| Banco | — | **sem migration**; um `UPDATE` novo em `key_repo.go` | nulo |
| Segredo da chave (ADR-0010) | descriptografia só no engine, no teste de chaves e no sync de modelos | mais um leitor: descriptografa, usa no header, zera | coberto por teste de log e revisão |

## 4. Contrato (a fundação #39 cria; as outras três só consomem)

### 4.1 Domínio — `internal/domain/quota.go` (pacote puro)

```go
type QuotaWindowKind string

const (
	QuotaWindow5h      QuotaWindowKind = "5h"
	QuotaWindowWeekly  QuotaWindowKind = "weekly"
	QuotaWindowMonthly QuotaWindowKind = "monthly"
	QuotaWindowOther   QuotaWindowKind = "other"
)

// QuotaWindow é uma janela de cota do plano, já normalizada pelo leitor.
type QuotaWindow struct {
	Kind      QuotaWindowKind // estável entre provedores
	Label     string          // texto de exibição: "5h", "semanal", "mensal", "MCP Tools"
	Duration  time.Duration   // 0 quando o provedor não informa
	UsedPct   *float64        // 0..100; nil se o provedor não informa
	ResetAt   *time.Time      // renovação da janela; nil se ausente ou inválida
	Unit      string          // unidade de Used/Total/Remaining ("credits", "tokens"); "" sem valores
	Used, Total, Remaining *float64
}

// QuotaSnapshot é a fotografia da cota de uma chave num instante.
type QuotaSnapshot struct {
	KeyID, ProviderID ID
	Source            string // "zai" | "kimi"
	PlanLabel         string
	Windows           []QuotaWindow
	ReadAt            time.Time
}

// Helpers PUROS (com testes de tabela):
func (s QuotaSnapshot) IsFresh(now time.Time, maxAge time.Duration) bool
func (s QuotaSnapshot) MaxUsedPct() *float64                 // maior UsedPct entre as janelas
func (s QuotaSnapshot) HeadroomPct() *float64                // 100 − MaxUsedPct
func (s QuotaSnapshot) OverThresholdWindows(pct float64) []QuotaWindow // UsedPct >= pct
func (s QuotaSnapshot) BlockedReset(now time.Time) (time.Time, bool)
// BlockedReset: entre as janelas com UsedPct >= 100 E ResetAt futuro, a
// renovação mais tardia. ok=false se não houver nenhuma.

type QuotaErrorKind string

const (
	QuotaErrNotSupported QuotaErrorKind = "not_supported"
	QuotaErrAuthFailed   QuotaErrorKind = "auth_failed"
	QuotaErrProvider     QuotaErrorKind = "provider_error"
	QuotaErrMalformed    QuotaErrorKind = "malformed_response"
	QuotaErrNetwork      QuotaErrorKind = "network_error"
)

type QuotaError struct {
	Kind   QuotaErrorKind
	Source string
	Status int    // status HTTP, quando houver
	Msg    string // já sanitizado e curto; nunca contém a chave
}
func (e *QuotaError) Error() string
func QuotaErrorKindOf(err error) (QuotaErrorKind, bool)

// QuotaReader lê a cota na API de uso. O segredo vem descriptografado e existe
// só durante a chamada.
type QuotaReader interface {
	Supports(providerBaseURL string) bool
	// KeyID, ProviderID e ReadAt são preenchidos por quem chama.
	ReadQuota(ctx context.Context, providerBaseURL, apiKey string) (*QuotaSnapshot, error)
}

// QuotaView guarda a última leitura por chave, em memória. Get é O(1), sem
// I/O — pode ser consultada no caminho de escolha de chave.
type QuotaView interface {
	Get(keyID ID) (QuotaSnapshot, bool)
	Put(snap QuotaSnapshot)
}
```

### 4.2 Lembrete em memória — `internal/adapters/store/quota_view.go`

`MemoryQuotaView` (`NewMemoryQuotaView()`): `map[ID]QuotaSnapshot` sob
`sync.RWMutex`; `Put` só substitui se a leitura nova for mais recente
(`ReadAt` maior ou igual). Teste com `-race`.

### 4.3 Serviço — `internal/quota/service.go` (+ `ports.go`)

```go
// Portas mínimas — subconjuntos dos repositórios concretos.
type KeySource interface {
	GetByID(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (*domain.ProviderKey, error)
	ListAll(ctx context.Context, orgID domain.OrganizationID) ([]domain.ProviderKey, error)
}
type ProviderSource interface {
	GetByID(ctx context.Context, orgID domain.OrganizationID, providerID domain.ID) (*domain.Provider, error)
}

type Config struct {
	ReadTimeout time.Duration // por chamada ao provedor
	SnapshotTTL time.Duration // idade máxima de uma leitura reaproveitada
}

func NewService(keys KeySource, providers ProviderSource, dec domain.KeyDecryptor,
	reader domain.QuotaReader, view domain.QuotaView, cfg Config, logger *slog.Logger, opts ...Option) *Service

// ReadForKey: chave já carregada (com ciphertext) → busca o provedor →
// Supports? senão QuotaErrNotSupported (sem descriptografar, sem rede) →
// Decrypt (zeroiza ao fim) → ReadQuota com timeout → carimba
// KeyID/ProviderID/ReadAt → view.Put → métrica → devolve.
func (s *Service) ReadForKey(ctx context.Context, orgID domain.OrganizationID, key *domain.ProviderKey) (domain.QuotaSnapshot, error)
func (s *Service) ReadKeyByID(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (domain.QuotaSnapshot, error)
// GetKeyQuota: devolve a leitura da view se mais nova que SnapshotTTL; senão
// lê de novo. force=true ignora a view.
func (s *Service) GetKeyQuota(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, force bool) (domain.QuotaSnapshot, error)
func (s *Service) Reader() domain.QuotaReader
```

Relógio injetável (`WithClock`), no padrão do repositório.

### 4.4 Leitores HTTP — `internal/adapters/providerquota/`

`Registry` implementa `domain.QuotaReader`. Tabela fixa **host → URL de uso**
(a URL nunca é montada a partir de entrada; só o host do endereço-base do
provedor decide a linha — sem risco de SSRF):

| Host do endereço-base | Leitor | URL de uso |
|---|---|---|
| `api.z.ai` | zai | `https://api.z.ai/api/monitor/usage/quota/limit` |
| `api.kimi.com` | kimi | `https://api.kimi.com/coding/v1/usages` |

Qualquer outro host → `QuotaErrNotSupported`. `NewRegistry(client *http.Client, opts...)`
com `WithTimeout`, `WithLogger`, `WithMaxBody` (256 KiB). Opção `WithHost(host,
readers...)` para registrar linhas — a tabela default tem só as duas acima
(hosts sem chave no pool ficam fora do escopo).

Pedido: `GET`, headers `Authorization: Bearer <chave>`, `Accept: application/json`;
corpo limitado; timeout por contexto usando o `http.Client` compartilhado do
proxy (`proxy.NewUpstreamClient`, `Timeout: 0`).

**zai** (fonte: openchamber `providers/zai.ts`, `zhipuai-coding-plan.ts`,
`utils/transformers.ts`)

- HTTP ≠ 200 → 401/403 = `auth_failed`; resto = `provider_error`.
- Envelope `{code, success, msg, data}`: `success == false` → `auth_failed` se
  `code` ∈ {1001, 1002, 1003, 1004} (conjunto pequeno, ajustável na validação
  ao vivo); senão `provider_error` com `msg` sanitizada.
- `data.level` (string) → `PlanLabel`.
- `data.limits[]`: `type` ∈ `TOKENS_LIMIT` | `CREDIT_LIMIT` | `TIME_LIMIT`;
  `unit` + `number` → duração (`unit` 3 = hora, `unit` 6 = semana; demais →
  duração 0); `percentage` → `UsedPct`; `nextResetTime` → `ResetAt` (epoch em
  segundos ou milissegundos; inválido → nil); `currentValue`/`usage`/
  `remaining` → Used/Total/Remaining com `Unit` = "credits" (`CREDIT_LIMIT`) ou
  "tokens" (`TOKENS_LIMIT`).
- Kind por duração: 5h → `5h`; 7d → `weekly`; 28–31d → `monthly`; senão
  `other`. `TIME_LIMIT` → `monthly`, rótulo "MCP Tools", duração 30d.
- Nenhuma janela legível → `malformed_response`. `Source = "zai"`.

**kimi** (fonte: openchamber `providers/kimi.ts`, `utils/formatters.ts`)

- HTTP 401/403 → `auth_failed`; outro ≠ 200 → `provider_error`.
- Formato novo: `usages.limit_5h`, `usages.limit_7d`, `usages.limit_month_total`,
  cada um `{used_ratio (0..1, número ou texto numérico), reset_time (RFC3339,
  epoch ou null)}` → janelas `5h` (5h), `weekly` (7d), `monthly` (duração 0).
  Entrada sem `used_ratio` válido é pulada.
- Formato antigo: `usage {limit, used, remaining, resetTime}` → janela
  `weekly`; `limits[]` com `window {duration, timeUnit}` + `detail {limit,
  used, remaining, resetTime}`; `timeUnit` ∈ `TIME_UNIT_MINUTE` | `TIME_UNIT_HOUR`
  | `TIME_UNIT_DAY`. Percentual = usado/limite (ou 100 − resto/limite), 0..100.
- Nenhuma janela nos dois formatos → `malformed_response`. `Source = "kimi"`.

Fixtures de teste: amostras de `zai.test.js` e `kimi.test.js` do openchamber
(mantidas em `/tmp/opencode/maestra-r12/ref/openchamber/` e no repositório de
referência) mais os dois envelopes de erro da sonda sem credencial.

### 4.5 Costura de banco — `internal/adapters/postgres/key_repo.go`

Um método novo, **criado na fundação porque #40 e #42 precisam dele** (evita
duas implementações conflitantes em paralelo):

```go
// AdjustAutoDisabled ajusta motivo, data de desbloqueio e dica de uma chave
// que JÁ está auto_desativada. ErrNotFound se a chave não estiver nesse estado.
func (r *KeyRepo) AdjustAutoDisabled(ctx context.Context, orgID domain.OrganizationID,
	keyID domain.ID, reason domain.KeyDisabledReason, disabledUntil time.Time, lastErrorHint *string) error
```

`UPDATE provider_keys SET disabled_reason=$3, disabled_until=$4,
last_error_hint=$5, updated_at=now() WHERE organization_id=$1 AND id=$2 AND
status='auto_disabled'`. Teste de integração com build tag `integration`
(pulado sem `AIPP_TEST_DB`), no padrão do repositório.

### 4.6 Configuração, métricas, comentários

- `internal/config`: `AIPP_QUOTA_READ_TIMEOUT` (8s) e `AIPP_QUOTA_SNAPSHOT_TTL`
  (15m); validação > 0.
- `internal/observability`: `aipp_quota_reads_total{source,result}` +
  `IncQuotaRead(source, result string)`; rótulos com sanitizador fechado
  (source ∈ zai|kimi|unknown; result ∈ ok|not_supported|auth_failed|
  provider_error|malformed_response|network_error).
- Comentários defasados que afirmam não existir API de cota:
  `internal/domain/plancycle.go` (cabeçalho) e `internal/routing/limit_layer.go`
  (cabeçalho) passam a citar a leitura da API (RF-14).

## 5. Componentes por issue

### 5.1 #39 — Fundação: leitura e painel (RF-14)

**Onda 1 (núcleo, sozinho):** §4.1 a §4.3, §4.5, §4.6, e:

- **Porta do consumidor em `admin`** (`key_quota.go`), no padrão do
  `ModelSyncRunner`: `SetKeyQuotaService(s KeyQuotaService)` (nil-safe →
  trecho de tela diz que a leitura não está configurada).
  ```go
  type KeyQuotaService interface {
      GetKeyQuota(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, force bool) (domain.QuotaSnapshot, error)
  }
  ```
- **Rota no grupo de páginas** (`/web/admin/`, sessão + papel admin, sem CSRF
  por ser GET): `GET /web/admin/keys/{id}/quota` → renderiza o partial
  `partials/key_quota.html` por `renderPartial` (hoje sem chamadores).
  `?refresh=1` força leitura nova. ID por `r.PathValue("id")`.
- **Partial** `web/templates/partials/key_quota.html`: "cota no provedor:" +
  uma janela por item (rótulo, % usado, "renova …"), plano quando houver,
  "lido HH:MM" e botão atualizar (`hx-get` com `refresh=1`). Erros como texto
  claro: sem leitura para este provedor / autenticação recusada / provedor
  indisponível / resposta não reconhecida / rede. Nunca um número.
- **`keys.html`**: um `div.c-key-row__meta` por cartão, depois do bloco de uso
  estimado, com `hx-get="/web/admin/keys/{{$k.ID}}/quota"`, `hx-trigger="load"`,
  `hx-swap="innerHTML"`. O bloco de uso estimado não é alterado.
- **Montagem** (`cmd/aipp/main.go`, bloco próprio `// === Cota real (épico #38) ===`):
  `MemoryQuotaView`, `Registry`, `quota.NewService` (com repositórios próprios a
  partir do pool e `buildDecryptor`), `adminApp.SetKeyQuotaService(...)`.
- **Documentação:** variáveis novas em `README.md` e `INSTALL.md`.

**Onda 2 (no mesmo worktree, depois do núcleo verificado):** §4.4 — os dois
leitores registrados na tabela default, com testes de fixtures.

**Testes:** helpers do domínio; `MemoryQuotaView` com `-race`; `Service` com
fontes, descriptografador e leitor falsos (caminho não suportado não
descriptografa nem chama rede); handler com `NewApp(nil, mockSessionStore, nil,
true, "")` + `SetKeyQuotaService(falso)` (padrão de `models_sync_test.go`);
parsers; tabela de hosts.

### 5.2 #40 — Data de desbloqueio pela leitura (RF-15)

- **Porta do consumidor em `routing`** (nova, opcional, nil-safe):
  ```go
  type QuotaResetResolver interface {
      ResolveExhaustedReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (time.Time, bool)
  }
  ```
  `AutoDisableManager.SetQuotaResetResolver(r)`. `KeyRepoPort` ganha
  `AdjustAutoDisabled` (§4.5).
- **Adapter** em arquivo novo `internal/quota/resolver.go`: `ReadKeyByID` →
  `BlockedReset(now)`.
- **Fluxo em `RecordError`** (o trecho síncrono não muda): depois de a
  transição vencer o CAS, se o provedor tiver leitor e o interruptor estiver
  ligado, dispara — **sem esperar** — uma resolução em segundo plano
  (`context.WithoutCancel(ctx)` + timeout da leitura, semáforo de 16; cheio →
  pula com log de depuração). Resolução com data válida (futura e ≤ 35 dias) →
  `AdjustAutoDisabled(reason=quota_exceeded, until=data, hint)` + evento de
  auditoria `quota_adjust` com `previous_disabled_until`, `disabled_until` e
  `source: quota_api`.
- **Precedência:** leitura da API > texto do erro > espera progressiva. A
  data provisória (texto do erro ou espera) fica valendo até a correção chegar.
- **Teste de chaves:** no caminho do 429 de `key_tester.go`, a mesma resolução
  em segundo plano após `ApplyTestStatus`.
- **Auditoria:** o evento da desativação passa a levar `disabled_until_source`
  (`error_text` | `backoff`); o ajuste é um evento próprio.
- **Testes:** leitor simulado com data; várias janelas; API fora; **API lenta
  (5 s) e `RecordError` retornando em milissegundos**; data absurda; provedor
  sem leitor; interruptor desligado.

### 5.3 #41 — Escolher chave pela folga (RF-16)

Muda **só o motor** (`internal/routing/engine.go`); a porta `LRUStore` e a
implementação em memória ficam como estão.

- Dependência opcional `QuotaView` (`engine.SetQuotaView`), nil-safe; campos
  de configuração: ligado/desligado, percentual de corte, idade máxima da
  leitura (`SnapshotTTL`).
- **Afinidade primeiro, sem mudança:** sessão existente vai para a chave
  lembrada mesmo que a leitura a dê como cheia — a regra de ouro manda; se a
  chamada falhar por cota, o failover existente resolve e #40/#42 agem.
- **Sessão nova** (depois de errar a afinidade), sobre as chaves utilizáveis e
  não excluídas:
  1. leituras frescas da `QuotaView`; sem nenhuma → LRU de hoje.
  2. `cheias` = chaves com alguma janela em percentual ≥ corte.
  3. `abertas` = restantes; se não sobrar nenhuma → o filtro é ignorado
     (nunca recusar por causa de leitura).
  4. entre as abertas **com** leitura, a de maior folga; empates (ε = 0,01) →
     desempate pelo LRU: `PickLeastUsed(provider, exclude ∪ demais)`.
  5. se a escolha falhar (candidata vencida, descriptografia), cai no LRU de
     hoje já excluindo as `cheias`.
- O fallback final do motor ("primeira utilizável não excluída") aplica as
  mesmas exclusões.
- Log de depuração com `key_id` e folga; nenhum segredo. Zero I/O: `Get` é
  consulta a mapa.
- **Testes:** 80% × 20% → vai para a de 20%; sessão existente mantida com
  outra chave mais folgada; cheia nunca escolhida; todas cheias → ignora o
  filtro; leitura vencida → comportamento atual; view que conta chamadas de
  rede → zero; interruptor desligado → comportamento atual.

### 5.4 #42 — Desativar antes de errar (RF-17)

- `internal/quota/poller.go`, padrão de `usage.RollupJob` (primeira execução
  imediata + ticker; `RunOnce`; erro por chave não derruba a rodada).
- Cada rodada: `KeySource.ListAll`; ignora `manual_disabled`; para cada chave
  de provedor com leitor, com no máximo N em paralelo: `ReadForKey` (alimenta
  a view — é o que mantém #41 e o painel frescos).
  - Chave **ativa** com `BlockedReset` → `TransitionToAutoDisabled(quota_exceeded,
    data, contadores atuais da chave)` + `IncKeyDisabled("auto")` + auditoria
    (`trigger: quota_poll`) + `lru.OnKeyDisabled`.
  - Chave **auto_desativada** por `quota_exceeded` ou `parse_failed_retry`:
    leitura com `BlockedReset` → `AdjustAutoDisabled(quota_exceeded, data)`;
    leitura **sem** janela esgotada e motivo `quota_exceeded` → data = agora
    (o agendador de reativação existente devolve a chave em ≤ 30 s).
  - `auth_failed`, `rate_limited`, `error_threshold` e leitura com erro →
    **nenhum estado muda** (só métrica e log sanitizado). Motivo: no Kimi uma
    chave comum é recusada no endpoint de uso e ainda assim conversa.
- Configuração: `AIPP_QUOTA_POLL_INTERVAL` (5m; `0` desliga),
  `AIPP_QUOTA_POLL_CONCURRENCY` (4). Métrica
  `aipp_quota_poll_disables_total`. Interrupção por contexto próprio, como as
  outras tarefas.
- **Testes:** janela em 100% desativa com a data certa e audita; janela
  renovada antecipa a volta; leitura recusada não muda estado; provedor sem
  leitor → zero chamadas; concorrência máxima respeitada.

## 6. Interruptores (12-factor, `internal/config`)

| Variável | Default | Efeito |
|---|---|---|
| `AIPP_QUOTA_READ_TIMEOUT` | `8s` | tempo máximo de cada leitura |
| `AIPP_QUOTA_SNAPSHOT_TTL` | `15m` | idade máxima de leitura reaproveitada |
| `AIPP_QUOTA_UNLOCK_ENABLED` | `true` | #40 |
| `AIPP_QUOTA_SELECT_ENABLED` | `true` | #41 |
| `AIPP_QUOTA_SELECT_SKIP_PCT` | `100` | #41: percentual a partir do qual a chave é "cheia" (50..100) |
| `AIPP_QUOTA_POLL_INTERVAL` | `5m` | #42; `0` desliga |
| `AIPP_QUOTA_POLL_CONCURRENCY` | `4` | #42: leituras em paralelo |

## 7. Segurança

- A chave vai só no header `Authorization`; o texto descriptografado é zerado
  após o uso (cópia imutável da string do header é inevitável — igual ao teste
  de chaves).
- Nunca `slog.Default()`; logger do `main` (sanitizado). Logs só com `key_id`,
  host, tipo de erro e duração.
- URLs de uso fixas por host (§4.4); `#nosec` só com justificativa na linha.
- Mensagens do provedor sanitizadas (`routing.SanitizeUpstreamMessage`) e
  truncadas antes de ir para `QuotaError.Msg`.
- Comentários em PT-BR, identificadores em EN; sem marcadores de fase.

## 8. Execução e integração

1. **Onda 1** — worktree `.worktrees/issue-39` (ramo `feat/39-fundacao-cota`):
   núcleo de #39 (§5.1) por um subagente; verificação; depois, no mesmo
   worktree, os leitores Z.ai e Kimi (§4.4). PR de #39 → `main`.
2. **Onda 2** — três worktrees criados a partir do fim do ramo de #39:
   `.worktrees/issue-40`, `issue-41`, `issue-42` (ramos `feat/40-…`, `feat/41-…`,
   `feat/42-…`). Três subagentes em paralelo.
3. **Arquivos compartilhados:** `cmd/aipp/main.go` (cada issue só no seu
   sub-bloco marcado), `internal/config/config.go` (campos próprios),
   `internal/observability/metrics.go` (métricas próprias), `README.md` /
   `INSTALL.md` (uma linha por variável). Integração sequencial: merge de #39
   primeiro; depois #40, #41 e #42, um por vez, com rebase e `make ci-local`
   depois de cada merge.
4. **Verificação** — veredito por critério de aceite, com evidência executada
   (`make ci-local` e testes novos rodando), antes de cada PR.

## 9. Riscos

| Risco | Mitigação |
|---|---|
| Formato real difere do openchamber | erro explícito; dois formatos da Kimi; conferência ao vivo no aceite; leitores isolados atrás da porta |
| Provedor muda/limita o endpoint | leitura defensiva, timeouts curtos, intervalo de 5 min, interruptores por comportamento |
| Leitura errada desliga chave boa | #42 só age com janela ≥ 100% e renovação futura; #41 nunca recusa; #40 nunca piora o que já foi decidido |
| Colisão nos arquivos compartilhados | sub-blocos marcados e integração sequencial com CI completo |
| Poluição de contexto do facilitador | subagentes por tarefa; relatórios destilados |
