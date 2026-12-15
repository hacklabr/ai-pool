# Desenho técnico — round R18 — Requisições simultâneas

> Class: RECORD — desenhado na sessão de 2026-12-15 (modo direto), a partir do
> `mini-briefing.md` e do `scope.md` desta pasta e do código lido em
> `main` (`bbe1aa7`). Decisões duradouras: ADR-0020. Cada filha lê as seções
> 1–3, 7–9 e a sua própria.

## 1. Resumo

Três mudanças encadeadas no mesmo tema:

| Filha | RF | Entrega técnica | Arquivos principais |
|---|---|---|---|
| #66 | RF-20 | Detector único de recusa de concorrência; no chain, recusa assim identificada não penaliza a chave (sem `OnKeyFailed`), entra em resfriamento curto e a requisição segue pelo failover como hoje; `error_class = rate_limit`; auditoria de borda `provider_key.cooldown`; teste de chaves passa a usar o detector | `internal/routing/{concurrency,limit_layer,errors,failover,engine,transition_audit}.go`, `internal/adapters/httpserver/admin/key_tester.go`, `internal/config/config.go`, `internal/observability/metrics.go`, `cmd/aipp/main.go` |
| #67 | RF-21 | `KeySlots` (em memória): em-voo por chave, saturação reativa com a recusa que a originou, filas por chave e "qualquer chave" por provedor; o chain espera antes de enviar (afinidade espera na própria chave; sessão nova re-resolve entre não-ocupadas; todas ocupadas → fila do provedor); teto de espera por chave (coluna nova, default global 5 min); ao estourar, repassa o 429 original; painel "ocupada"; métricas | `internal/routing/{slots,failover,engine}.go`, `internal/domain/{entities,stores}.go`, `internal/adapters/postgres/key_repo.go` + migration, `internal/adapters/httpserver/admin/{admin,providers}.go`, `web/templates/pages/keys.html`, `internal/config/config.go`, `internal/observability/metrics.go`, `cmd/aipp/main.go` |
| #68 | RF-22 | Botão "Desativar" também em `auto_disabled` (ao lado de "Forçar reativação"); handler notifica o LRU (porta nova, nil-safe) e audita o estado anterior; teste de que o agendador não reativa `manual_disabled` | `web/templates/pages/keys.html`, `internal/adapters/httpserver/admin/{admin,providers}.go`, testes |

Ordem: #66 sozinha → #67 → #68 em paralelo (não toca `internal/routing/`).

## 2. Encaixe na arquitetura atual (Condensed: análise de fit)

- **Hexagonal (ADR-0003):** nenhuma dependência externa nova. `KeySlots` é
  estado em processo, como `AutoDisableManager` e `MemoryLRUStore` — vive em
  `internal/routing` (ou `internal/adapters/store` se preferir manter o
  `routing` só com a porta; a porta `domain.KeyOccupancyView` e o
  `domain.SlotLimiter` ficam em `internal/domain/stores.go`). O App admin
  consome só a porta de leitura `KeyOccupancyView`, injetada por setter
  nil-safe (padrão já usado em `admin.go`: `SetKeyQuotaService`,
  `SetQuotaOutcomeView`; skill `di-setter-nil-safe`).
- **Hot path (ADR-0004):** todas as operações novas são em memória (mapa +
  mutex + canais). Nenhuma chamada de rede ou banco entra na escolha, na
  espera nem na saturação. A re-resolução durante a espera reusa as três
  consultas que `ResolveKeyWithAffinity` já faz hoje por tentativa (reativação
  lazy, provedor por modelo, chaves utilizáveis) — não adiciona I/O novo; ver
  §7 para o custo.
- **Afinidade (ADR-0019):** "afinidade vence folga" continua; soma-se "afinidade
  não migra por ocupação" (ADR-0020). `AffinityStore` não muda.
- **Timeouts (RF-02):** a espera acontece **antes do envio ao provedor**, sob o
  contexto do request (timeout total 10 min, `server.go:388`). O teto por chave
  é `min(cap da chave, prazo do contexto)`. Primeiro byte e chunk ocioso só
  passam a contar depois do envio — não mudam.
- **Interruptores ("nunca pior que hoje"):** `AIPP_KEY_WAIT_ENABLED=false`
  desliga a fila e deixa só a RF-20 (resfriamento + failover);
  `AIPP_CONCURRENCY_COOLDOWN=0` desliga o resfriamento (a não-penalização
  continua).

## 3. ADR-0020 — decisão duradoura (resumo; texto completo no ADR)

Recusa de concorrência identificada **espera em vez de fazer failover**; a
saturação de uma chave é **reativa** (o provedor sinaliza, o pool obedece — sem
número configurado de simultâneas); a espera tem teto por chave (default 5 min)
e, ao estourar, o cliente recebe o **429 original do provedor**. Modifica a
regra de failover do RF-01 (exceção para concorrência) e estende a ADR-0019.

## 4. Filha #66 — nunca bloquear a chave (RF-20)

### 4.1 Detector único — `internal/routing/concurrency.go`

Função PURA (sem I/O, sem estado), thread-safe:

```go
// IsConcurrencyRefusal reporta se a resposta do provedor é uma recusa por
// limite de requisições simultâneas (transitória: o provedor pede que as
// requisições em curso terminem). Vale para o roteamento e para o teste de
// chaves — regra da #33, agora também para 429.
func IsConcurrencyRefusal(providerSlug string, statusCode int, body []byte) bool
```

Regras (corpo = até 4 KB, como `readErrorBody`):

- Status fora de {403, 429} → false.
- Texto (qualquer provedor, case-insensitive): `concurrent (request )?limit`
  (regex movida de `key_tester.go`) **ou** `concurrency_limit_exceeded`
  **ou** `concurrency limit` → true.
- Z.ai (`zai`/`z-ai`), com status 429: código `1302` ou `3009` no corpo
  (`"code":"1302"` ou `"code":1302`, reusar `reZaiCode`) → true. `1305` (falta
  de capacidade do modelo, não é concorrência da conta) → false.
- Kimi (`kimi`/`moonshot`): coberto pela regra de texto (403 ou 429).

`key_tester.go` remove `reConcurrentLimit`/`isTransientLimit403` e passa a
chamar `routing.IsConcurrencyRefusal` — em `decideTestAction`, o caso
"429 + concorrência" passa a **não persistir** (como o 403 de concorrência já
faz); o 403 de concorrência mantém o comportamento da #33. As amostras reais
do `limit_layer_test.go` e do `key_tester_test.go` viram casos de teste do
detector (Kimi 403 real da produção, Kimi 429 da doc oficial, Z.ai 1302,
Z.ai 3009, Z.ai 1305 negativo, 429 de cota negativo).

### 4.2 Classificações

- `ClassifyLimitLayer`: novo valor `LimitLayerConcurrency = "concurrency"`
  — retornado **antes** das regras por provedor quando
  `IsConcurrencyRefusal` é verdadeiro. Vocabulário passa a ser usado no
  `limit_layer` da auditoria.
- `ClassifyErrorClass`: concorrência → `"rate_limit"` (antes da regra
  `401/403 → auth`). Assim `usage_logs.error_class` deixa de dizer `auth`.
- `usage_logs` e o resto do caminho de registro não mudam. **Nota da
  implementação (2026-12-15):** tentativas recusadas (retryable) nunca passam
  por `HandleResponse`, e o proxy só registra a resposta entregue — ao esgotar
  o chain grava apenas 502 + `requests_total` (`server.go:337-343`, invariante
  da #43). Logo o `rate_limit` do classificador é latente em `usage_logs`; a
  visibilidade real da recusa é a auditoria de borda, a métrica e o log
  (desvio 2 do registro da rodada).

### 4.3 Chain — `FailoverChain.Execute`, ramo `FailureRetryable`

Hoje: `readErrorBody` → `penalizeAndBackoff` (`OnKeyFailed` + `triedKeys` +
backoff). Novo:

1. `errBody := readErrorBody(...)` (como hoje).
2. Se `IsConcurrencyRefusal(slug, statusCode, errBody)`:
   - **não** chamar `OnKeyFailed` (não conta, não dispara espera progressiva);
   - `engine.OnKeyConcurrencyRefused(ctx, orgID, keyID, providerID, slug, statusCode, errBody)`
     (método novo em `domain.RoutingEngine`/`RoutingEngine`): marca o
     resfriamento da chave (`cooldown[keyID] = now + AIPP_CONCURRENCY_COOLDOWN`,
     mapa em memória com mutex), audita **na borda** (só quando a chave entra
     em resfriamento — repetição dentro do resfriamento não gera nova linha)
     com `AuditActionCooldown = "provider_key.cooldown"` e metadata
     `{reason: "rate_limited", trigger: "concurrency_limit", status_code,
     provider_slug, limit_layer: "concurrency", error_message: sanitizada,
     cooldown: "<duração>"}` — best-effort como as outras auditorias;
     incrementa `aipp_key_concurrency_refusals_total{provider}`;
   - `triedKeys += keyID`; backoff; próxima chave (**como hoje** — até a #67
     substituir por espera quando a fila estiver ligada).
3. Caso contrário: caminho de hoje, intacto.

### 4.4 Resfriamento na escolha de sessão nova — `RoutingEngine`

- `ResolveKeyWithAffinity`: chaves em resfriamento ficam **fora** da escolha de
  sessão nova (folga, LRU e fallback final) — mesma mecânica de `rank.full`
  (`quotaRank`). Afinidade **não** olha o resfriamento (afinidade vence; se a
  chave recusar de novo, o passo 4.3 trata).
- Se todas as candidatas estiverem em resfriamento, o filtro é ignorado
  ("nunca pior que hoje").
- Resfriamento expirado → volta a ser candidata normalmente (nada a limpar: a
  comparação é `now < until`).

### 4.5 Configuração, métrica, wiring

- `config.Config.ConcurrencyCooldown time.Duration` — `AIPP_CONCURRENCY_COOLDOWN`
  (default `5s`; `< 0` inválido; `0` desliga o resfriamento). Validar em
  `Validate()`.
- `observability.IncKeyConcurrencyRefusal(provider string)` →
  `aipp_key_concurrency_refusals_total{provider}` (CounterVec; helper no
  padrão de `metrics.go`).
- `cmd/aipp/main.go`: passar o cooldown ao engine (opção `WithConcurrencyCooldown`
  ou setter — seguir o estilo de `SetQuotaView`).

### 4.6 Testes (detector de corrida obrigatório)

- `concurrency_test.go`: tabela com as amostras reais (positivas e negativas).
- `limit_layer_test.go`/`errors_test.go`: concorrência → `concurrency` /
  `rate_limit`.
- `failover_test.go`: cinco recusas de concorrência em 2 min → `RecordError`
  nunca é chamado e a chave segue `enabled`; a requisição segue pela próxima
  chave; recusa de cota/auth/5xx continua chamando `OnKeyFailed`.
- `engine_test.go`: após o resfriamento, sessão nova não escolhe a chave;
  expirado, volta; afinidade ignora o resfriamento; todas em resfriamento →
  filtro ignorado.
- `auto_disable_test.go` existente continua passando (limiar intocado).
- `key_tester_test.go`: 429 + "concurrent request limit" → não persiste;
  429 de cota → `quota_exceeded` como hoje.

## 5. Filha #67 — vaga por chave e fila de espera (RF-21)

### 5.1 `KeySlots` — `internal/routing/slots.go` (porta em `domain`)

Estado em memória, por chave (`keyID`), thread-safe (mutex único é suficiente
para ~30 usuários):

- `inflight int` — requisições em curso (desde o envio até o fim da resposta,
  inclusive o stream).
- `saturated bool`, `level int` (em-voo no momento da recusa), `since time.Time`,
  `refusal` (status + corpo até 4 KB da recusa que saturou a chave).
- fila por chave (FIFO de canais) e fila "qualquer chave" por provedor.

Porta mínima em `domain/stores.go` (o chain e o engine dependem só dela):

```go
// SlotLimiter controla a ocupação de cada chave (RF-21).
type SlotLimiter interface {
    // Acquire registra a requisição como em curso na chave e bloqueia enquanto
    // a chave está ocupada, até: vaga (Release na chave), sondagem (a cada
    // cooldown), o teto de espera, ou o contexto acabar. Retorna a função de
    // liberação (chamar exatamente uma vez) e o tempo esperado.
    Acquire(ctx context.Context, keyID, providerID ID, waitCap time.Duration) (release func(), waited time.Duration, err error)
    // MarkSaturated marca a chave como ocupada a partir de uma recusa de
    // concorrência do provedor (status + corpo originais, para o repasse ao
    // estourar o teto). level = em-voo no momento da recusa.
    MarkSaturated(keyID, providerID ID, level int, statusCode int, body []byte, hold time.Duration)
    // IsSaturated / Inflight / Waiters — leitura para o motor e o painel.
    IsSaturated(keyID ID) bool
    Inflight(keyID ID) int
    Waiters(keyID ID) int
    // WaitAny espera uma vaga em qualquer chave do provedor (fila "qualquer
    // chave") até o teto ou o contexto acabar.
    WaitAny(ctx context.Context, providerID ID, waitCap time.Duration) error
}
```

Regras:

- **Vaga:** `release()` decrementa `inflight`; se a chave está ocupada e
  `inflight < level`, a ocupação **termina** (vaga real); em qualquer
  decremento, **um** espera-da-fila da chave é acordado (FIFO); se não há
  espera na chave, acorda **um** espera da fila "qualquer chave" do provedor.
- **Sondagem:** enquanto a chave está ocupada, a cada `hold` (= cooldown, 5 s)
  **um** espera é acordado para sondar (caso do cliente externo usando a mesma
  chave: `level = 0`, nenhuma liberação nossa vai acontecer).
- Erros: `domain.ErrKeyWaitExhausted` quando o teto estoura; `ctx.Err()` sem
  wrap quando o contexto acaba (mesmo contrato do chain, #43).
- `MarkSaturated` com `hold` também é o resfriamento da #66: substitui o mapa
  `cooldown` do engine (a #66 fica valendo pela mesma peça). Com
  `AIPP_KEY_WAIT_ENABLED=false`, o chain só marca e segue (sem `Acquire`).

### 5.2 Chain — ciclo de vida por tentativa

Em cada iteração do `Execute`, **depois** de resolver e **antes** de montar o
request (só quando `AIPP_KEY_WAIT_ENABLED`):

```
cap := resolution.Key.ConcurrencyWaitCap ?? cfg.KeyWaitCap
if resolution.ViaAffinity || !resolution.Saturated:
    release, waited, err := slots.Acquire(ctx, keyID, providerID, cap)
else:                       // sessão nova e TODAS ocupadas
    if err := slots.WaitAny(ctx, providerID, cap); err != nil { … }
    continue                // re-resolve: escolhe entre as não-ocupadas
Observa métrica de espera; em err:
    ErrKeyWaitExhausted → repassa ao cliente a recusa guardada da chave
                          (status + corpo ORIGINAIS, WriteHeader + bytes;
                          committed = true) e retorna
    ctx.Err()              → retorna ctx.Err() sem wrap (não penaliza)
```

`release()` é chamada **exatamente uma vez** em toda saída da iteração: sucesso,
erro do cliente, erro recuperável (penalizado ou não), falha pós-commit,
cancelamento, erro de construção do request. Para streams, o `release()` só
acontece depois que `HandleResponse` retorna (fim do stream) — o provedor conta
a vaga até o último evento.

Ramo de **recusa de concorrência** (fila ligada) — substitui o "seguir pelo
failover" da #66:

1. `release()` (a recusada não ocupou vaga no provedor);
2. `slots.MarkSaturated(keyID, providerID, level = slots.Inflight(keyID),
   statusCode, errBody, hold = cooldown)` + métrica + auditoria de borda
   (como na #66 — agora pelo `KeySlots`/engine);
3. **sem** `OnKeyFailed`, **sem** `triedKeys`, **sem** backoff (a espera é a
   pausa); `continue` → a re-resolução manda a afinidade para a mesma chave
   (espera nela) e a sessão nova para outra não-ocupada, ou devolve
   `Saturated` e ela espera na fila do provedor.

Demais erros: caminho de hoje, intacto (`OnKeyFailed` + `triedKeys` + backoff).

### 5.3 Engine — chaves ocupadas na escolha

- `ResolveKeyWithAffinity` recebe o `SlotLimiter` (nil-safe) e trata chave
  ocupada como `rank.full`: fora da folga, do LRU e do fallback de sessão nova.
  Afinidade ignora (vence).
- `KeyResolution.Saturated bool`: `true` quando a escolha recaiu sobre chave
  ocupada — acontece quando **todas** as utilizáveis estão ocupadas (o LRU
  escolhe entre elas mesmo assim, para o chain saber o provedor e esperar).
- `KeyResolution` ganha também `ConcurrencyWaitCap` (cópia de
  `Key.ConcurrencyWaitCap`) — o chain não precisa de DB.

### 5.4 Teto por chave — domínio, migration, API, painel

- `domain.ProviderKey.ConcurrencyWaitCap *time.Duration` (nil = default
  global). `KeyRepo` (`GetByID`, `ListUsableByProvider`, `ListAll`) lê a
  coluna; `UpdateMetadata` grava.
- Migration `add_key_concurrency_wait_cap` (`make migrate-new
  name=add_key_concurrency_wait_cap`, par up/down, skill `convencao-migrations`):
  `ALTER TABLE provider_keys ADD COLUMN concurrency_wait_cap_ms INTEGER NULL
  CHECK (concurrency_wait_cap_ms > 0)`; down remove a coluna.
- `handleAdminUpdateKey` aceita `concurrency_wait_cap_ms` (opcional; vazio/0 →
  NULL = default). Skill `handlers-admin` (parse dual JSON/form, envelope).
- `keys.html`: no modal de edição, campo "Espera máxima por vaga (minutos)"
  (vazio = padrão); no cartão, selo **"ocupada"** (tom de alerta, como
  "subutilizada") e, no rodapé, "N em curso · M na fila" quando houver.
- Lista de chaves (`GET /api/web/admin/keys`): novos campos
  `concurrency_wait_cap_ms` (omitempty), `inflight`, `saturated`, `waiters`
  — lidos da porta `domain.KeyOccupancyView` (`Inflight`, `IsSaturated`,
  `Waiters`), injetada no App admin por `SetKeyOccupancyView` (nil-safe; sem
  view → campos ausentes, nunca 500).

### 5.5 Configuração, métricas, wiring

- `config`: `KeyWaitEnabled bool` (`AIPP_KEY_WAIT_ENABLED`, default true);
  `KeyWaitCap time.Duration` (`AIPP_KEY_WAIT_CAP`, default `5m`, `> 0`).
  `ConcurrencyCooldown` já existe da #66.
- Métricas (padrão de `metrics.go`): `aipp_key_inflight{provider}` (Gauge),
  `aipp_key_waiters{provider}` (Gauge), `aipp_key_wait_duration_seconds{provider}`
  (Histogram; buckets 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300),
  `aipp_key_wait_exhausted_total{provider}` (Counter). Gauges por provedor =
  soma das chaves do provedor.
- `cmd/aipp/main.go`: construir o `KeySlots`, injetar no engine e no chain
  (ou via `ChainWrapper`), e `SetKeyOccupancyView` no App admin.

### 5.6 Testes (detector de corrida obrigatório)

- `slots_test.go`: (a) afinidade espera e é atendida pela mesma chave quando
  `release()` abre a vaga — não migra; (b) `WaitAny` acorda com a liberação em
  qualquer chave do provedor; (c) enquanto ocupada, nenhuma `Acquire` retorna
  sem vaga/sondagem/teto; (d) teto estourado → `ErrKeyWaitExhausted` e a
  recusa guardada é a original; (e) contexto cancelado durante a espera →
  `ctx.Err()` e o espera sai da fila (sem vazamento de goroutine); (f)
  `level = 0` (cliente externo) → a sondagem acorda; (g) `inflight` volta a 0
  após sucesso, erro, cancelamento e stream interrompido.
- `failover_test.go`: ciclo completo com `httptest` — 429 de concorrência na
  chave de afinidade → espera → 200 na mesma chave (uma só chave tentada);
  sessão nova com uma chave ocupada → vai para a outra sem esperar; todas
  ocupadas → espera; teto → cliente recebe status e corpo ORIGINAIS do 429;
  nenhuma `Acquire` sem `release` (asserção no `Inflight` final).
- `engine_test.go`: ocupadas fora da escolha de sessão nova; todas ocupadas →
  `Saturated = true`; afinidade ignora.
- Admin: `UpdateMetadata` + `handleAdminUpdateKey` com/sem o campo; lista de
  chaves com e sem a view injetada; renderização do selo "ocupada" e dos botões.
- Estrutural: `internal/routing` continua sem importar `net/http` client nem
  `pgx` (testes por construção; `go vet`).

## 6. Filha #68 — "Desativar" em chave auto-desativada (RF-22)

- `keys.html` (linhas 99–115): "Desativar" para `enabled` **e**
  `auto_disabled`; "Forçar reativação" para `auto_disabled` **e**
  `manual_disabled` (hoje é o `{{else}}` de `enabled` — passa a ser condição
  própria). Os dois botões lado a lado na auto-desativada. Legenda
  ("Auto-desativada — sistema desativou; reativa na data agendada") ganha a
  nota "ou o admin desativa de vez".
- `handleAdminForceDisableKey` (`providers.go:354`): (1) `GetByID` antes da
  transição para capturar `previous_status`, `previous_reason`,
  `previous_disabled_until` → metadata da auditoria
  `provider_key.manual_disable` (ação e métrica como hoje); (2)
  `TransitionToManualDisabled` (já funciona a partir de qualquer status —
  `key_repo.go:223` —, zera `disabled_until`, motivo `manual`); (3) notificar o
  LRU: porta nova no App admin `keyPoolNotifier interface { OnKeyDisabled(ctx,
  keyID) error }` + `SetKeyPoolNotifier` (nil-safe — skill
  `di-setter-nil-safe`); `main.go` injeta o `lruStore`.
- Agendador: `ListToReactivate` já filtra `status = 'auto_disabled' AND
  disabled_until IS NOT NULL` — nenhum código; **teste novo** garantindo que
  `manual_disabled` com `disabled_until` NULL nunca é listada/reativada, e
  que `IsUsable` segue false.
- "Forçar reativação" continua sujeito à guarda da RF-18 (`forceEnableWithGuard`) — intocado.
- Testes: handler `auto_disabled → manual_disabled` (status, motivo `manual`,
  data NULL, metadata da auditoria com o estado anterior, notificação do LRU);
  `enabled → manual_disabled` como hoje; renderização dos botões por status.

## 7. Análise de impacto e regressão

- **Erros não-concorrência** (auth, cota, 5xx, rede): caminho intocado —
  `failover_test.go`, `auto_disable_test.go`, `engine_test.go` e
  `key_tester_test.go` atuais precisam passar sem alteração de asserção.
- **Mudança de comportamento intencional:** 429 de concorrência no teste de
  chaves passa a não persistir (antes: `quota_exceeded` + 1 h) — registrado no
  PRD (RF-03) e no CHANGELOG.
- **Latência:** requisição com afinidade pode esperar até o teto (5 min por
  default) em vez de errar/migrar — decisão do humano (ADR-0020). Requisição
  de sessão nova só espera quando todas as chaves estão ocupadas.
- **Custo da espera:** uma re-resolução por desperte (3 consultas que já
  existem por tentativa). Com sondagem de 5 s e poucos esperas, é desprezível
  para ~30 usuários; se crescer, a #67 pode reusar a resolução no caminho de
  afinidade (não incluído).
- **Memória/goroutines:** estado por chave é O(chaves); esperas são
  limitados pelas requisições concorrentes e todos saem por contexto
  (shutdown cancela os contexts dos requests). Nenhuma goroutine periódica
  própria é necessária (a sondagem usa `time.After` dentro de `Acquire`).
- **Restart:** saturação e em-voo se perdem (aceitável — a primeira rajada
  reaprende; igual ao contador de erros).
- **1 réplica:** estado consistente por construção (ADR-0001).

## 8. Limitações conhecidas (registrar, não cobrir)

- **Z.ai derruba a conexão** em vez de responder 4xx em alguns casos de
  concorrência (relatos no endpoint Anthropic): chega como erro de rede, sem
  corpo — não há o que classificar; segue o caminho de hoje (conta para o
  limiar). Fica em `architecture.md` §8.
- **Cliente externo usando a mesma chave:** o em-voo do pool subestima; a
  sondagem periódica cobre, com espera possivelmente maior.
- **Timeout do cliente menor que a espera:** o cliente cancela; o pool limpa a
  fila; o cliente vê o próprio timeout, não o 429.

## 9. Documentação viva a atualizar (ramo da rodada)

PRD: RF-20/21/22 novos; RF-01 (exceção de concorrência no failover), RF-03
(não conta; #33 vale para 429), RF-05 (ocupada, espera máxima, Desativar em
auto-desativada), RNF-O (métricas). Jornadas: 1c (uso contínuo — espera no
pico) e 2 (admin — ocupada, espera máxima, Desativar). Arquitetura: §3
(diagrama), subseção "Concorrência por chave" e §8 (limitação). ADR-0020.
CHANGELOG `[Unreleased]`: uma entrada por filha, no PR da filha.

## 10. Notas de implementação (adendo de 2026-12-15, após a entrega)

O que só a implementação definiu — registrado para o desenho e a documentação
viva contarem a mesma história:

- **#66:** o detector e o resfriamento ficaram como desenhados; a auditoria de
  borda usa `AuditActionCooldown` e o `ClassifyLimitLayer` ganhou
  `concurrency`. A metade `usage_logs` do critério não é observável (desvio 2):
  tentativas recusadas não geram linha de uso (invariante da #43).
- **#67:** `MarkSaturated` devolve a borda (bool) — auditoria atômica sob
  rajada; esgotamento do teto = `domain.WaitExhaustedError` tipado (status e
  corpo originais); teto de espera **por requisição** (não por `Acquire`) para
  um espera sondado nunca ficar indefinidamente; ocupação com nível 0 expira
  por `hold`; `release` idempotente + `defer` no chain; recusa repassada pelo
  `HandleResponse` (cabeçalhos do provedor não são guardados); formulário do
  painel em minutos; `NoteProvider` para o slug nas métricas; o resfriamento da
  #66 foi absorvido pelo `KeySlots`; comentários em PT-BR (convenção do
  repositório em `code-style.md` — o brief do especialista dizia EN, estava
  errado). Helm não expõe nenhuma variável `AIPP_QUOTA_*`/`AIPP_CONCURRENCY_*`
  no `values.yaml` — chart intocado, como na #66.
- **#68:** portas locais `keyStore`/`auditStore` no App admin para testar o
  handler com fakes (padrão hexagonal; nenhum call site mudou); `SetLogger`
  nil-safe (o pacote não tinha logger e `slog.Default()` é proibido); o
  notificador degrada "seguir sem notificar" (não 503), como a issue pede.
