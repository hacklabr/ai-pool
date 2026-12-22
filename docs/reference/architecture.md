# Arquitetura — AI Provider Pool

> Criado em: 2026-08-13 · Última revisão: 2026-12-15 (concorrência por chave, §4b; cota mensal da assinatura Kimi, §4)
> Regra: doc desatualizado é corrigido ou marcado como obsoleto — nunca deixado apodrecendo em silêncio.
> Documento vivo de referência: descreve **como o produto é hoje**. Decisões e seus
> motivos vivem em `decisions/` (ADRs).

**O que é:** proxy/load-balancer de LLMs compatível com a API OpenAI. Cadastra múltiplas chaves
de provedores (Gemini, Mistral, DeepSeek, Z.ai, Kimi…) e distribui requisições entre elas com
balanceamento LRU, failover transparente, afinidade de cache de contexto, auto-disable/reativação
de chaves, leitura da cota real do plano por chave (painel, desbloqueio, escolha de chave e
desativação antecipada — §4), controle de concorrência por chave (recusa de simultâneas espera a
vaga em vez de penalizar a chave — §4b), governança (usuários, tokens `sk-aipp-...`, RBAC) e
auditoria.
Interface admin server-rendered (Go `html/template` + HTMX + Alpine.js + ECharts).

**Stack:** Go 1.26 (`net/http` puro no hot path; Beego apenas como placeholder residual),
PostgreSQL 16 (pgx/v5 + pgxpool), golang-migrate, Prometheus client, Argon2id. Deploy:
Dockerfile multi-stage (distroless) + Helm chart com PostgreSQL nativo.

## 1. Visão geral — arquitetura hexagonal

O código segue Ports & Adapters estrito (ADR-0003): `internal/domain` não importa transporte nem
infraestrutura (ver `internal/domain/doc.go`); toda dependência externa entra via interface
definida no domínio (ou porta mínima local no pacote consumidor) e é composta no `cmd/aipp/main.go`.

```mermaid
C4Container
    title AI Provider Pool — containers

    Person(client, "Cliente", "SDK OpenAI / coding tools / curl")
    Person(adminUser, "Admin/Usuário", "browser (HTMX UI)")

    System_Boundary(aipp, "AI Provider Pool (1 binário, 1 réplica)") {
        Container(proxy, "Proxy Core", "net/http puro, http.Flusher", "/v1/* e /api/* — auth Bearer, rate-limit, failover, streaming SSE")
        Container(admin, "Admin App", "net/http ServeMux + html/template", "/web/*, /api/web/* — sessão + CSRF, CRUD, dashboard")
        Container(routing, "Routing Engine", "internal/routing", "LRU + afinidade + failover chain + auto-disable + scheduler + desbloqueio pela cota")
        Container(usage, "Usage Pipeline", "internal/usage", "collector async (batch) + rollup job")
        Container(quota, "Quota Subsystem", "internal/quota + adapters/providerquota", "leitura da cota real por chave: serviço, poller, corretor de desbloqueio, leitores HTTP por host")
        Container(stores, "Stores in-memory", "internal/adapters/store", "LRU, afinidade, sessões, rate-limit, view de cota (Opção A, sem Redis)")
        Container(crypto, "Crypto envelope", "internal/adapters/crypto", "AES-256-GCM + KEK externa")
    }

    ContainerDb(pg, "PostgreSQL 16", "pgx/v5", "schema, chaves cifradas, usage_logs particionado, rollups, audit")
    System_Ext(providers, "Provedores LLM", "Gemini, Mistral, DeepSeek, Z.ai, Kimi (HTTPS)")
    System_Ext(eso, "ESO / Secrets", "External Secrets Operator", "KEK + token_pepper como arquivos readOnly")

    Rel(client, proxy, "POST /v1/chat/completions", "Bearer sk-aipp-...")
    Rel(adminUser, admin, "HTTPS + cookie de sessão")
    Rel(proxy, routing, "ResolveKeyWithAffinity / OnKeySucceeded / OnKeyFailed")
    Rel(proxy, usage, "Record(UsageEvent) não-bloqueante")
    Rel(routing, stores, "LRU/afinidade + QuotaView na escolha de sessão nova (memória, sem I/O)")
    Rel(routing, quota, "QuotaResetResolver (desbloqueio, em segundo plano)")
    Rel(routing, pg, "repos + CAS de status", "pgx")
    Rel(usage, pg, "InsertBatch / UpsertRollups")
    Rel(admin, pg, "CRUD repos")
    Rel(admin, quota, "KeyQuotaService (trecho 'cota no provedor') + QuotaUnlockScheduler (429 do teste)")
    Rel(quota, stores, "QuotaView (última leitura por chave)")
    Rel(quota, pg, "chaves/provedores + transições + audit")
    Rel(quota, providers, "API de uso (URL fixa por host)", "HTTPS")
    Rel(proxy, providers, "repasse transparente (SSE)", "HTTPS")
    Rel(admin, providers, "teste de chaves", "HTTPS")
    Rel(crypto, eso, "KEK via arquivo /etc/aipp/kek")
```

Pontos estruturais:

- **Um único `http.Server`** com `composeHandler` (cmd/aipp/main.go:794) que roteia por
  precedência de path: `/api/web/*` → admin (antes do prefixo `/api/` do proxy), depois
  proxy (`/healthz`, `/readyz`, `/metrics`, `/v1/*`, `/api/*`), depois admin UI
  (`/web/*`, `/static/*`, `/invite/*`, `/`), e por último um Beego placeholder residual.
- **Beego é vestigial**: `web.Router("/", &placeholderBeegoController{})` e `conf/app.conf`
  existem apenas para compat; nenhuma rota real usa Beego. Todo o tráfego real é net/http puro.
- **Single-replica por design** (ADR-0001): todos os stores são in-memory; a troca futura por
  Redis é pavimentada pelas portas (`domain.LRUStore`, `AffinityStore`, `SessionStore`,
  `RateLimiter`) sem tocar o hot path.

## 2. Mapa de módulos

| Módulo (path) | Responsabilidade | Dependências-chave |
|---|---|---|
| `cmd/aipp` | Entrypoint: config, composição de adapters, subcomandos CLI (`--migrate-only`, `--bootstrap-admin-username`), graceful shutdown, background jobs (scheduler de reativação, rollup, model sync, poller de cota) | todos os `internal/*` |
| `internal/config` | Config 12-factor via env vars; validação dev/prod (prod exige `DATABASE_URL`, `KEK_PATH`, pepper, `SSRF_ALLOW_HTTP=false`) | stdlib |
| `internal/domain` | Entidades (User, APIToken, Provider, ProviderKey, Model), portas (stores, validators, engine, crypto), erros sentinelas, SSRF guard, Argon2id, tokens `sk-aipp-`, convites, sessões; cota real por chave (`quota.go`: fotografia `QuotaSnapshot`, janelas normalizadas, classificação de falhas `QuotaError` — inclui `no_plan` —, portas `QuotaReader`/`QuotaView`), motivos de desativação (`ReasonNoPlan`, sem data) | stdlib + argon2id |
| `internal/routing` | RoutingEngine (afinidade → escolha por folga na cota → LRU; chaves ocupadas fora da escolha de sessão nova), FailoverChain (stateful, backoff exponencial com full jitter via crypto/rand; recusa de concorrência espera a vaga em vez de fazer failover), KeySlots (em-voo por chave, saturação reativa, filas de espera — §4b), detector de concorrência `IsConcurrencyRefusal`, AutoDisableManager (threshold 5 erros/2min, backoff crescente; recusa de concorrência não conta), ParserRegistry (extrai data de liberação de cota), QuotaUnlockCorrector (corrige a data de desbloqueio pela leitura, fora do request), ReactivationScheduler (tick 30s) | domain, observability |
| `internal/usage` | Collector assíncrono (canal 10k, batch 100, flush 1s, dead-letter), parser de `usage` do provedor (non-stream + SSE), RollupJob (agrega última hora a cada 1min) | domain, postgres |
| `internal/quota` | Leitura da cota real: `Service` (carrega chave → provedor → há leitor? → decifra → lê com timeout → carimba a fotografia → view → métrica), `Resolver` (adapter para `routing.QuotaResetResolver`), `Poller` (rodada periódica: desativa chave ativa com janela esgotada, corrige data de chave auto-desativada) | domain, routing (portas e constantes de auditoria), observability |
| `internal/observability` | Métricas Prometheus (`aipp_*`), helpers únicos com sanitizers de label | prometheus/client_golang |
| `internal/adapters/httpserver/proxy` | Proxy Core: auth middleware (DB hit), parse parcial do body, forwarder (bytes originais, allowlist de headers, strip de prefixo `/v1`/`/api`), streaming SSE com 3 timeouts, erros formato OpenAI, registro de uso | domain, config, observability |
| `internal/adapters/httpserver/failover` | ChainWrapper: integra routing.FailoverChain ao proxy.Server sem import cíclico; computa conversationKey (X-Session-Id/X-Conversation-ID ou hash SHA-256 do prefixo) | proxy, routing |
| `internal/adapters/httpserver/admin` | UI + API admin: sessões (cookie httpOnly + CSRF double-submit), RBAC (role admin/user), CRUD completo, convites, teste de chaves (429 de cota dispara a correção da data pela leitura; 403/429 de concorrência não altera status; 200 só ativa com plano, #60), guardas `no_plan` (force-enable 409, cadastro nasce desativado), "Desativar" também em chave auto-desativada (audita o estado anterior, notifica o LRU), dashboard/auditoria JSON, bloco "cota no provedor" por chave (faixas, medidores, motivo do provedor), selo "ocupada" e campo "espera máxima por vaga" por chave, helper de template `keyDisabledReasonLabel`, templates | postgres, domain |
| `internal/adapters/postgres` | Pool pgx, migrations (golang-migrate + embed.FS), 10 repositórios (`*_repo.go`), TokenValidator (HMAC+pepper, constant-time), KeyResolver, adapters de portas do routing (`routing_adapters.go`), `KeyRepo.AdjustAutoDisabled`, `KeyRepo.ApplyTestStatus` (única escrita `auto_disabled` sem data, usada pelo `no_plan`) | pgx/v5, golang-migrate |
| `internal/adapters/store` | Implementações in-memory: LRU (com dirty-tracking + flush debounce 60s), afinidade (TTL 30min, LRU eviction), sessões (12h), rate-limit (x/time/rate), `MemoryQuotaView` (última leitura de cota por chave), IdentityDecryptor (dev) | domain, x/time |
| `internal/adapters/providerquota` | Leitores HTTP da API de uso por host (`Registry` implementa `domain.QuotaReader`; tabela fixa `api.z.ai` → Z.ai, `api.kimi.com` → Kimi; `parse.go` decodificação defensiva: percentual, epoch/RFC3339, duração → janela normalizada; resposta real híbrida da Kimi; payload vazio e "no coding plan" classificados como `no_plan`; extensão opcional de gift reset da Z.ai — listagem/consumo de resets bancados, só `api.z.ai` tem linha) | domain, routing (`SanitizeUpstreamMessage`) |
| `internal/adapters/crypto` | Envelope encryption AES-256-GCM: map KEK por `encryption_key_id` (rotação), formato `nonce‖ciphertext‖tag`, `LoadKEKFromFile` (32 bytes raw) | stdlib crypto |
| `internal/adapters/security` | `SanitizingHandler` (slog): redação por nome de atributo + regexes de secrets (tokens sk-aipp, Bearer, AWS/Google keys, Authorization) | stdlib slog |
| `migrations/` | Fonte de verdade do schema (10 pares up/down), embed.FS | golang-migrate |
| `web/` | Templates (8+ telas) + CSS ITCSS/BEM via embed.FS; JS libs via CDN com SRI | html/template |
| `deploy/helm/ai-pool` | Chart completo: app Deployment, PostgreSQL StatefulSet nativo, migration Job hook, ESO, Ingress (annotations SSE), NetworkPolicy | Helm v3 |

## 3. Fluxo de uma requisição de proxy

```mermaid
sequenceDiagram
    autonumber
    participant C as Cliente
    participant P as proxy.Server
    participant TV as TokenValidator (DB)
    participant RL as RateLimiter (mem)
    participant FW as failover.ChainWrapper
    participant FC as routing.FailoverChain
    participant E as RoutingEngine
    participant KS as routing.KeySlots (mem)
    participant U as Upstream (provedor)
    participant UC as usage.Collector
    participant DB as PostgreSQL

    C->>P: POST /v1/chat/completions (Bearer sk-aipp-...)
    P->>TV: Validate(token) — DB hit por request<br/>(key_id lookup → HMAC constant-time → user ativo?)
    TV-->>P: user + token (401 genérico se inválido)
    P->>P: lê body (MaxBytesReader, 413 se exceder),<br/>parse parcial {model, stream}
    P->>RL: Allow("token:<id>") — 429 + Retry-After se excedido<br/>(registrado no usage_log com error_class=rate_limit)
    P->>FW: ExecuteProxyRequest(ctx c/ overall timeout)
    FW->>FW: conversationKey = X-Session-Id | X-Conversation-ID<br/>| hash SHA-256 do prefixo das mensagens
    loop até sucesso, esgotamento ou teto de espera
        FC->>E: ResolveKeyWithAffinity(model, convKey, exclude=triedKeys)
        E->>DB: reativação lazy de chaves expiradas +<br/>provider por model + chaves usable
        E->>E: afinidade? → senão folga da cota em memória (RF-16) → LRU (PickLeastUsed) → decrypt AES-GCM<br/>chaves ocupadas ficam fora da escolha de sessão nova (§4b)
        FC->>KS: Acquire: conta em-voo e ESPERA enquanto a chave está ocupada<br/>(afinidade espera na própria chave; sessão nova espera a fila do provedor; teto por chave, RF-21)
        FC->>U: request (auth trocada, body ORIGINAL, UA override)
        alt 2xx
            U-->>C: resposta (copy ou streaming SSE; commit)
            FC->>E: OnKeySucceeded (LRU MarkUsed + afinidade Remember + reset contador)
            FC->>UC: RecordProxyUsage(tokens, latência, provider/key)
        else 400/404/413 (erro do cliente)
            U-->>C: repassado sem failover
        else 403/429 de CONCORRÊNCIA (corpo identifica limite simultâneo, RF-20)
            FC->>KS: MarkSaturated (chave ocupada; NÃO penaliza) — auditoria de borda provider_key.cooldown
            Note over FC: sem OnKeyFailed, sem triedKeys, sem backoff; teto estourado →<br/>repassa ao cliente o 429 ORIGINAL do provedor (ADR-0020)
        else 401/403/429/5xx/rede (retryable)
            FC->>E: OnKeyFailed → AutoDisableManager.RecordError
            Note over E,DB: ≥5 erros/2min → CAS status=auto_disabled<br/>disabled_until = data parseada do erro<br/>ou backoff crescente (1m→24h)
            Note over E: após o CAS vencer: leitura da cota em segundo plano (§4)<br/>troca a data provisória pela renovação real (RF-15)
            FC->>FC: triedKeys += key; backoff full-jitter; próxima chave
        end
        FC->>KS: release (fim da tentativa: stream encerrado, erro ou cancelamento)
    end
    UC-->>DB: batch insert usage_logs (async; falha → dead-letter)
    Note over DB: RollupJob (1min) agrega usage_logs → usage_rollups<br/>ReactivationScheduler (30s) reativa chaves cujo disabled_until passou<br/>Quota Poller (AIPP_QUOTA_POLL_INTERVAL, 5m) relê a cota de cada chave,<br/>alimenta a view e desativa a chave com janela esgotada (§4)
```

Invariantes importantes:
- **Body nunca é re-serializado** — os bytes exatos do cliente vão ao upstream (preserva cache
  de contexto e compatibilidade com campos desconhecidos).
- **"Committed"**: após o primeiro byte útil escrito ao cliente, não há mais failover;
  erro posterior é terminal (`ErrFailoverAborted`).
- **Erros do provedor não-2xx são repassados no formato original**; só erros do proxy usam o
  envelope OpenAI (`internal/adapters/httpserver/proxy/errors.go`).
- Resposta traz header `X-Context-Cache: HIT|MISS` (afinidade vs LRU/folga).
- O flusher persiste `last_used_at` das chaves "dirty" no DB a cada 60s (debounce), e o boot
  faz seed do LRU a partir do DB — o ranking LRU sobrevive a restarts (main.go:699-728).
- A escolha por folga não adiciona I/O ao hot path: é uma consulta a mapa em memória
  (`MemoryQuotaView`); a leitura no provedor acontece só fora do request (§4).
- **Recusa de concorrência não penaliza e não migra** (RF-20/RF-21, ADR-0020): a chave fica
  ocupada em memória (`KeySlots`, §4b) e a requisição espera a vaga; o em-voo por chave nunca
  vaza — `release` em toda saída da tentativa.

## 4. Subsistema de cota real dos planos (RF-14 a RF-18, ADR-0019)

Os planos Z.ai GLM Coding Plan e Kimi Code expõem uma **API de uso** autenticada pela própria
chave do plano. O pool lê essa API e guarda a **última leitura de cada chave em memória**
(`domain.QuotaView`); a mesma `MemoryQuotaView` também guarda, pela extensão opcional
`domain.QuotaOutcomeView`, o desfecho e o instante da última tentativa (sucesso ou classe de
erro), inclusive quando não há fotografia. Toda decisão de roteamento consulta só essa memória —
nenhuma chamada de rede entra no caminho do request. Não há migration: só leitura de colunas
existentes e um `UPDATE` novo (`KeyRepo.AdjustAutoDisabled`).

**Componentes** (cada um atrás de uma porta mínima; tudo nil-safe e com interruptor):

| Componente | Papel | Porta que satisfaz / consome |
|---|---|---|
| `internal/domain/quota.go` | Contrato puro: `QuotaSnapshot`/`QuotaWindow` (janelas `5h`/`weekly`/`monthly`/`other`, % usado, renovação, unidade), helpers (`IsFresh`, `MaxUsedPct`, `HeadroomPct`, `BlockedReset` = renovação mais tardia entre as janelas esgotadas), `QuotaError`/`QuotaErrorKind`, `QuotaOutcome`, portas `QuotaReader`, `QuotaView` e a extensão opcional `QuotaOutcomeView` | — |
| `internal/adapters/store/quota_view.go` | `MemoryQuotaView`: `map[ID]QuotaSnapshot` e `map[ID]QuotaOutcome` sob `RWMutex`; `Put` e `PutOutcome` só substituem por leitura não mais antiga | implementa `domain.QuotaView` e `domain.QuotaOutcomeView` |
| `internal/adapters/providerquota` | `Registry` (`domain.QuotaReader`): tabela FIXA host → URL de uso + interpretador (`zai.go`, `kimi.go`, helpers em `parse.go`); GET com `Authorization: Bearer`, corpo limitado, timeout por contexto, classificação das falhas; remove a chave de qualquer mensagem de erro; extensão opcional `GiftResetReader` (`zai_gift.go`): lista e consome resets bancados da Z.ai (escolha do registro no servidor, o mais próximo de expirar) | implementa `domain.QuotaReader` |
| `internal/quota/service.go` | `Service`: chave → provedor → `Supports`? (senão `not_supported`, sem decifrar nem rede) → `Decrypt` (zeroiza) → `ReadQuota` com timeout → carimba `KeyID/ProviderID/ReadAt` → `view.Put` → registra sucesso ou `QuotaErrorKind` na extensão `QuotaOutcomeView` → `aipp_quota_reads_total`; falhas locais anteriores ao provedor não viram outcome; `GetKeyQuota` reaproveita a leitura por `SnapshotTTL`; `force` ignora a view; extensão de gift reset (`gift.go`: `GiftResets`/`UseGiftReset` — mesma composição, escolha do registro no servidor, sentinelas `ErrGiftUnsupported`/`ErrNoGiftAvailable`, sem tocar na fotografia nem na métrica) | consome `KeySource`, `ProviderSource`, `domain.KeyDecryptor`, `domain.QuotaReader`, `domain.QuotaView` |
| `internal/quota/resolver.go` | `Resolver`: leitura nova → `BlockedReset`; falha = `ok=false` | implementa `routing.QuotaResetResolver` |
| `internal/routing/quota_unlock.go` | `QuotaUnlockCorrector`: depois de uma desativação por cota, agenda (sem esperar, semáforo de 16, `WithoutCancel` + timeout) a resolução e ajusta a data/motivo; auditoria `provider_key.quota_adjust` (`trigger: quota_api`); **não agenda nem ajusta `quota_monthly`** (#72 — a leitura não vê a cota mensal) | consome `QuotaResetResolver`, `QuotaAdjuster`, `KeyTransitionAuditor` |
| `internal/quota/poller.go` | `Poller`: tarefa periódica (primeira rodada imediata + ticker) que relê a cota de todas as chaves elegíveis, alimenta a view, desativa a chave ativa com janela esgotada (ajuste idempotente: motivo já `quota_exceeded` e data igual à renovação ±1 s → sem gravação nem evento) e tira a chave sem plano (`no_plan`, 2 leituras consecutivas em memória, `disabled_until` NULL — inclusive **convertendo** a auto-desativada por cota/espera/**`quota_monthly`** com retorno agendado, idempotente, `WithPollerNoPlanDisable`); chave `quota_monthly` nunca tem a data ajustada (#72); auditoria com `trigger: quota_poll` | consome `*Service`, `KeySource`, `ProviderSource`, `PollerDeps` (`TransitionToAutoDisabled`, `AdjustAutoDisabled`, `ApplyTestStatus`), `domain.LRUStore`, `KeyTransitionAuditor` |

**Fluxos:**

1. **Painel → serviço.** Cada cartão de `/web/admin/keys` pede `GET /web/admin/keys/{id}/quota`
   (`hx-trigger="load"`; `?refresh=1` força leitura nova). O handler (`admin/key_quota.go`,
   porta `KeyQuotaService`) chama `GetKeyQuota`, que devolve a leitura da view se mais nova que
   `SnapshotTTL` — senão lê de novo no provedor — e renderiza `partials/key_quota.html` como
   fragmento. Erros viram texto claro dentro do fragmento, nunca 0%; só no erro do provedor o
   texto carrega o motivo informado por ele (mensagem já sanitizada e sem a chave, truncada em
   80 runas — ex.: "erro do provedor: Service Unavailable"), o `no_plan` tem texto próprio
   ("sem plano de código ativo no provedor") e cada erro tem tom (`warning` = pede ação;
   `muted` = sem leitura, nada a fazer). O bloco traz **uma linha compacta por janela** (rótulo
   · barra curta, até 12 rem · percentual arredondado a uma casa com `role="meter"` · selo
   "esgotada" · detalhe), com faixas de cor (normal < 70%, atenção ≥ 70%, crítica ≥ 95%,
   "esgotada" ≥ 100%). O cartão mostra a data de retorno em destaque e o motivo em PT-BR
   (`keyDisabledReasonLabel`), mas `partials/key_return.html` substitui a data pelo aviso "sem
   plano de código ativo no provedor — sem reativação automática" enquanto o último outcome for
   `no_plan`; a resposta de cota inclui essa mesma área com `hx-swap-oob="true"`
   (`id="key-return-N"`), e uma leitura normal restaura a data ainda persistida. A legenda
   "Estados" fica numa linha única quebrável (`.c-key-legend`); "Atualizar cotas" relê todas
   (`?refresh=1`) e "Testar todas" faz a página voltar com a cota nova (flag em `sessionStorage`).
   Chave Z.ai com reset bancado disponível ganha por janela (5h/semanal) o botão 🎁 de gift reset:
   `POST /api/web/admin/keys/{id}/quota/gift-reset` consome o gift escolhido no servidor, relê a
   cota (force) e reativa a chave `auto_disabled` por `quota_exceeded` quando não sobrou janela
   esgotada (guarda `no_plan`); o desfecho vai na linha `.c-quota__giftmsg` dentro do fragmento e
   o consumo é auditado (`provider_key.gift_reset_use`). Fotografia de origem `kimi` não consulta
   gifts.
2. **Poller → view.** A cada `AIPP_QUOTA_POLL_INTERVAL` o `Poller` lista as chaves da
   organização, pula `manual_disabled`, provedores inativos e sem leitor, e lê as demais com
   até `AIPP_QUOTA_POLL_CONCURRENCY` em paralelo (cada leitura também conta na métrica).
3. **Escolha → view (sem I/O).** Em sessão nova, o `RoutingEngine` (`SetQuotaView`) classifica
   as candidatas pela leitura fresca: cheias (≥ `AIPP_QUOTA_SELECT_SKIP_PCT`) ficam fora; entre
   as abertas ganha a de maior folga, com o LRU como desempate e plano B. Afinidade não é
   afetada. Se todas constarem cheias, o filtro é ignorado.
4. **Desativação → leitura em segundo plano.** `AutoDisableManager.RecordError` (e o 429 do
   teste de chaves, via `admin.QuotaUnlockScheduler`) chama `Schedule` depois que o CAS vence;
   a data provisória fica valendo até o corretor trocá-la pela renovação real. Nada disso
   atrasa ou altera a resposta ao cliente.

**Conta sem plano de código (RF-18, #60):** a leitura classificada `no_plan`
(`domain.QuotaErrNoPlan` — Z.ai: envelope 200 `code:500` com msg "…coding plan"; Kimi: corpo
vazio `{}`) é a única que desativa uma chave. Na **segunda leitura consecutiva** de chave ativa
(contador em memória, zerado por qualquer outro resultado e perdido no restart), o `Poller`
grava `auto_disabled` + `no_plan` + `disabled_until` NULL via `ApplyTestStatus(ok=false, até
nil)` — nem o agendador nem a reativação lazy a devolvem. Como `ApplyTestStatus` não tem CAS,
a chave é **recarregada antes de gravar** e só segue se ainda estiver ativa (encurta, sem
eliminar, a janela de corrida com um disable manual — limitação documentada em `disableNoPlan`).
O interruptor `AIPP_QUOTA_NO_PLAN_DISABLE` chega por `WithPollerNoPlanDisable` e desliga só a
desativação automática. A **mesma contagem** converte a chave já `auto_disabled` por
`quota_exceeded` ou `parse_failed_retry` com retorno agendado: na segunda leitura `no_plan`
consecutiva ela vira `no_plan` com `disabled_until` NULL — o agendador olha só a data e a
devolveria ao pool sem plano (visto ao vivo nas chaves Z.ai 4, 5 e 15); a conversão é
idempotente (quem já está `no_plan` não é tocada) e a auditoria leva motivo e data anteriores.
As **guardas de ativação** ficam no admin (`providers.go` e
`key_tester.go`), todas com leitura forçada (`force=true`) e só barrando o `no_plan` positivo:
force-enable recusado com 409 + envelope `no_plan`; teste de chave cujo 200 ativaria mantém
`auto_disabled` + `no_plan` (auditoria `provider_key.test_disable`, `trigger: quota_read`);
cadastro registra a chave já desativada (auditoria `provider_key.auto_disable`,
`trigger: key_create`). O plano voltando, o `Poller` ajusta a data para agora e o agendador a
devolve; com a janela esgotada, vira `quota_exceeded` com a renovação real. A migration
`202612141400_add_key_disabled_reason_no_plan.{up,down}.sql` amplia o CHECK de
`provider_keys.disabled_reason` para aceitar `no_plan` (down reclassifica como `auth_failed`).

**Wiring (`cmd/aipp/main.go`):** bloco `// === Cota real dos planos (épico #38) ===` cria
`MemoryQuotaView`, `providerquota.NewRegistry(upstreamClient, WithLogger(logger),
WithTimeout(cfg.QuotaReadTimeout))` e `quota.NewService` (repositórios
próprios sobre o pool + `buildDecryptor`); `// === Desbloqueio pela leitura (RF-15, #40) ===`
cria o `QuotaUnlockCorrector` (`quota.NewResolver` + `KeyRepo` + auditoria) só com DB,
interruptor ligado e serviço; `buildRoutingEngine(cfg, logger, pool, quotaUnlock)` recebe o
corretor e devolve `(engine, scheduler, lruStore, cancel)`; em seguida o `(#41)` liga
`engine.SetQuotaView(quotaView, QuotaSelectSkipPct, QuotaSnapshotTTL)` e o `(#42)` monta o
`quota.NewPoller` com o `lruStore` devolvido, iniciado com contexto próprio e cancelado no
shutdown. O admin recebe `SetKeyQuotaService`, `SetQuotaOutcomeView` (a mesma `MemoryQuotaView`)
e `SetQuotaUnlockCorrector`. Sem DB, nada disso é montado.

**Interruptores e métricas:**

| Variável | Default | Efeito |
|---|---|---|
| `AIPP_QUOTA_READ_TIMEOUT` | `8s` | tempo máximo de cada leitura — chega ao `Service`, ao `Registry` (`WithTimeout`) e à resolução do corretor |
| `AIPP_QUOTA_SNAPSHOT_TTL` | `15m` | idade máxima de uma leitura reaproveitada (painel e escolha de chave) |
| `AIPP_QUOTA_UNLOCK_ENABLED` | `true` | corretor da data de desbloqueio (RF-15) |
| `AIPP_QUOTA_SELECT_ENABLED` | `true` | escolha por folga em sessão nova (RF-16) |
| `AIPP_QUOTA_SELECT_SKIP_PCT` | `100` | % usado a partir do qual a chave é "cheia" (50..100) |
| `AIPP_QUOTA_POLL_INTERVAL` | `5m` | intervalo do poller; `0` desliga |
| `AIPP_QUOTA_POLL_CONCURRENCY` | `4` | leituras em paralelo por rodada (≥ 1 com o poller ligado) |
| `AIPP_QUOTA_NO_PLAN_DISABLE` | `true` | desativação automática da chave sem plano (2 leituras `no_plan` consecutivas); as guardas de ativação continuam |

Métricas: `aipp_quota_reads_total{source,result}` (fonte `zai|kimi|unknown`; resultado `ok`
ou a classe do erro — `not_supported`, `auth_failed`, `provider_error`, `malformed_response`,
`network_error`, `no_plan` — uma por tentativa, de qualquer origem) e `aipp_quota_poll_disables_total`
(uma por desativação antecipada por janela esgotada, ao lado de `aipp_keys_disabled_total{reason="auto"}`;
a desativação por `no_plan` conta só nesta última). Logs só
com `key_id`, host, tipo de erro e duração — nunca a chave, a URL ou o corpo.

## 4b. Concorrência por chave (RF-20/RF-21, ADR-0020)

Os planos limitam quantas requisições ficam em curso ao mesmo tempo na conta, e o pool não sabe
o número (não publicado; muda sem aviso). Em vez de configurar um limite, o pool **obedece ao
sinal do provedor**: a recusa de concorrência identificada no corpo da resposta (texto
"concurrent request limit"/"concurrency limit" em 403 ou 429 — o Kimi responde 403 na prática e
429 na documentação; código `1302`/`3009` na Z.ai) **não penaliza a chave** (não conta para o
limiar de 5 erros/2 min, não dispara a espera progressiva, não grava `auth`) e marca a chave
como **ocupada**. Tudo em memória, sem I/O no hot path.

| Componente | Papel | Porta que satisfaz / consome |
|---|---|---|
| `internal/routing/concurrency.go` | `IsConcurrencyRefusal(slug, status, corpo)` — detector PURO, único para roteamento e teste de chaves (a regra da #33 passa a valer também para 429); `ClassifyLimitLayer` ganha o valor `concurrency`; `ClassifyErrorClass` devolve `rate_limit` | — |
| `internal/routing/slots.go` | `KeySlots`: por chave, `inflight` (do envio ao fim do stream), ocupação (`saturated`, nível de em-voo na recusa, status + corpo ORIGINAIS da recusa), fila FIFO por chave e fila "qualquer chave" por provedor. Vaga = `release` que baixa o em-voo abaixo do nível da recusa, ou sondagem a cada `AIPP_CONCURRENCY_COOLDOWN` (cliente externo usando a mesma chave) | implementa `domain.SlotLimiter`; leitura pelo painel via `domain.KeyOccupancyView` (setter nil-safe no App admin) |
| `internal/routing/failover.go` | Ciclo por tentativa: `Acquire` (espera) → envio → `release` em toda saída. Recusa de concorrência: `MarkSaturated` e **sem** `OnKeyFailed`/`triedKeys`/backoff — a re-resolução manda a afinidade para a mesma chave e a sessão nova para outra não-ocupada; `ErrKeyWaitExhausted` → repassa ao cliente a recusa original guardada | consome `domain.SlotLimiter` |
| `internal/routing/engine.go` | Chave ocupada fica fora da escolha de sessão nova (como as cheias da RF-16); com todas ocupadas, devolve a escolhida com `Saturated=true` para o chain esperar na fila do provedor; afinidade ignora ocupação (vence) | consome `domain.SlotLimiter` (nil-safe) |
| `provider_keys.concurrency_wait_cap_ms` | Teto de espera por chave (NULL = default `AIPP_KEY_WAIT_CAP`, 5 min); migration `add_key_concurrency_wait_cap`; editável no modal da chave | — |

Interruptores: `AIPP_KEY_WAIT_ENABLED` (ligado; desligado = só a não-penalização, com
resfriamento curto e failover como antes) e `AIPP_CONCURRENCY_COOLDOWN` (5 s; 0 = sem
resfriamento). A espera acontece antes do envio, sob o contexto do request (tempo total 10 min);
o teto efetivo é `min(cap da chave, prazo do contexto)`, aplicado **por requisição**. Métricas por
provedor: `aipp_key_concurrency_refusals_total`, `aipp_key_inflight`, `aipp_key_waiters`,
`aipp_key_wait_duration_seconds`, `aipp_key_wait_exhausted_total`. Limitação conhecida: §8,
item 14.

**Como foi construído (2026-12-15, #66 e #67):** `MarkSaturated` devolve a borda (entrou na
ocupação agora?) para a auditoria de borda `provider_key.cooldown` ficar atômica sob rajada; o
esgotamento do teto é o erro tipado `domain.WaitExhaustedError` (carrega status e corpo
originais); a liberação da vaga é idempotente (`sync.Once`) e o chain a chama em toda saída da
tentativa (`defer`); o painel lê a ocupação pela porta `domain.KeyOccupancyView` (setter nil-safe
`SetKeyOccupancyView`, `admin/key_occupancy.go`) e envia o teto em minutos
(`concurrency_wait_cap_min`; a API aceita ms); o slug do provedor para as métricas chega ao
`KeySlots` por `NoteProvider` (chamado pelo engine, sem I/O). O resfriamento da #66 (mapa no
engine) foi absorvido pelo `KeySlots` — um mecanismo só.

## 5. Persistência

**Cota mensal da assinatura Kimi (#72, R19).** A API de uso do Kimi não expõe a cota
mensal da membresia para as contas do pool (as amostras reais só trazem `limit_5h` e
`limit_7d`), mas o provedor recusa com 429 "monthly usage limit" quando ela esgota — e
congela o Kimi Code mesmo com cota restante nas janelas lidas. O pool trata o caso pela
mensagem: `classifyKimi` → `monthly`; com a **data de renovação do plano** da chave
(`plan_renewal_date`, campo que o admin preenche), `AutoDisableManager.RecordError` e o
teste de chaves gravam `quota_monthly` com `disabled_until = domain.NextPlanRenewal(...)`
(próxima ocorrência do dia do mês, 00:00 UTC, estritamente futura; auditoria
`disabled_until_source: plan_renewal`) — a leitura da data acontece só no caminho de falha,
nunca na escolha de chave. Poller (RF-17) e correção de data (RF-15) não mexem em
`quota_monthly`; o scheduler devolve na data. Sem a data, vale o comportamento anterior
(`parse_failed_retry` + espera progressiva no roteamento; 1 h no teste) e `last_error_hint`
recebe o marcador que o painel transforma em aviso.

Tabelas (migrations `202606252100` + 9 incrementais):

| Tabela | Papel | Notas |
|---|---|---|
| `organizations` | tenant (MVP: só id=1) | seed no init |
| `users` | usuários admin/user | Argon2id; soft-disable (`status`+`disabled_at`); sem DELETE físico |
| `api_tokens` | tokens `sk-aipp-[key_id8]-[secret48]` | só `key_id` + `token_hmac` (HMAC-SHA256+pepper); partial unique index por `key_id` entre ativos |
| `providers` | provedores LLM | `base_url` validada por SSRF guard; `api_spec` pavimenta parsers |
| `provider_keys` | chaves de provedores (ativo mais sensível) | `encrypted_value` AES-256-GCM; máquina de estados `enabled/auto_disabled/manual_disabled`; `disabled_until` (NULL quando não há retorno agendado: manual, `auth_failed`, `no_plan`); contadores de erro; `version` (lock otimista); CHECK `disabled_reason` inclui `no_plan` (migration 202612141400) e `quota_monthly` (migration 202612151942 — cota mensal da assinatura Kimi, §4); `concurrency_wait_cap_ms` (NULL = default; teto de espera por vaga, §4b); `plan_renewal_date` (âncora do ciclo mensal — usada pelo caso `quota_monthly`) |
| `models` | modelos por provedor | `context_window`, `output_limit`, `modalities`, `model_aliases`/`model_pricing` JSONB |
| `rate_limits` | **configuração** de rate limit | contagem fica em memória (x/time/rate), nunca no DB por request |
| `usage_logs` | log por requisição | **PARTITION BY RANGE (created_at)**, mensal |
| `usage_rollups` | agregação horária p/ dashboard | tabela física com upsert por substituição (ADR-0021); PK composta (org,user,provider,model,bucket_hour) |
| `audit_log` | auditoria append-only | sem FK física; GRANTs de append-only são responsabilidade de IaC (comentado na migration, não aplicado) |
| `usage_logs_dead_letter` | retrabalho de inserts falhos | complementa o collector |
| `invitation_tokens` | convites de uso único | só hash SHA-256; FK ON DELETE SET NULL (migration 202607070000) |

**Particionamento de `usage_logs`:** partições mensais. A migration inicial pré-cria
2026-06 a 2026-09 + partição `DEFAULT` (catch-all; INSERT fora de partição cai ali — sinal de
alerta operacional). A manutenção é automatizada (ADR-0022, issue #6): o CronJob K8s horário
`<release>-partitions` roda `aipp --partitions-maintain`, que pré-cria as partições do mês
corrente + 2 (`AIPP_PARTITIONS_MONTHS_AHEAD`), movendo em transação única as rows já caídas na
DEFAULT para a partição nova, e aplica a retenção D9 por DROP aos 90 dias
(`AIPP_PARTITIONS_RETENTION_DAYS`), purgando também rows órfãs da DEFAULT. A DEFAULT nunca é
derrubada.

**Rollups:** `RollupJob` roda a cada 1 minuto agregando a janela `[primeira hora não
consolidada, agora)` — guarda de lacuna via watermark de horas fechadas (ADR-0021) — e persiste
por upsert de SUBSTITUIÇÃO (`col = EXCLUDED.col`): a hora fechada é reescrita com o total final
(absorvendo lag do collector no minuto final), a hora corrente reflete os logs parciais e
re-agregar nunca soma — o dashboard/"meu uso" vê dados recentes sem inflar totais. Downtime ≥ 1h
é recuperado no primeiro tick seguinte. Reconstrução histórica one-shot: `aipp --rebuild-rollups`
(TRUNCATE + única INSERT…SELECT agregada sobre `usage_logs` na janela de retenção de 90d; issue #47).

## 6. Cross-cutting

- **Criptografia envelope (KEK):** `provider_keys.encrypted_value` = `nonce(12)‖ciphertext‖tag`
  AES-256-GCM. KEK de 32 bytes raw carregada de arquivo (`KEK_PATH`, montado readOnly via
  Secret/ESO — nunca env var, nunca no DB). `encryption_key_id` (default `v1`) suporta rotação
  gradual (map de KEKs em `AESGCMCrypto`). Em dev sem KEK: `IdentityDecryptor` (plaintext) com
  warning loud. Valor decifrado vive só na request e é zeroizado (`defer zeroBytes`).
- **Tokens de API:** valor completo só existe na geração; DB guarda `key_id` público +
  `token_hmac` (HMAC-SHA256 com pepper ≥32B; pepper via arquivo em prod). Validação com DB hit
  por request + comparação constant-time → revogação imediata.
- **Sessões admin:** server-side, in-memory (TTL absoluto 12h), cookie `aipp_sess` httpOnly +
  `aipp_csrf` (não-httpOnly) com CSRF double-submit + comparação contra o token da sessão.
  Login com Argon2id + timing equalization (fake hash) + rate-limit por IP. Segregado do Bearer
  do proxy. Pipeline: `csrf → sessionAuth → requireRole` (ordem importa — ver comentário do
  bug F9 em `admin.go:326-332`).
- **Rate limiting:** token bucket in-memory (x/time/rate) por escopo `token:<id>` (proxy) e
  `login_ip:<ip>` (login). Defaults: burst 10, 60 req/min.
- **Observabilidade:** logs JSON estruturados via slog com `SanitizingHandler` global
  (redação por nome de atributo e por regex — `sk-aipp-*`, Bearer, Authorization etc.).
  Métricas Prometheus sempre instrumentadas (`aipp_proxy_requests_total`,
  `aipp_proxy_request_duration_seconds`, `aipp_failover_attempts_total`, `aipp_tokens_total`,
  `aipp_keys_disabled_total`, `aipp_key_reactivations_total`, `aipp_quota_reads_total`,
  `aipp_quota_poll_disables_total`); endpoint `/metrics` **gateado**
  por `ENABLE_METRICS` (default false). Helpers públicos com sanitizers de label
  (`unknown` para vazio) evitam explosão de cardinalidade.
- **SSRF guard:** `domain.ValidateProviderURL` no cadastro de providers — scheme http(s),
  blocklist de loopback/RFC1918/link-local (inclui 169.254.169.254)/multicast; resolve DNS e
  rejeita se **qualquer** IP for bloqueado. Em prod `http://` é proibido (config.Validate).

## 7. Deploy

- **Dockerfile multi-stage:** builder `golang:1.26.6-alpine` (cache de `go mod download`,
  `CGO_ENABLED=0`, `-trimpath -ldflags "-s -w"`) → runtime `gcr.io/distroless/base-debian12:nonroot`
  (UID 65532, CA roots para HTTPS aos provedores — deliberadamente não é `static`). Migrations e
  assets web vão embutidos via `//go:embed` — nenhum arquivo solto na imagem.
- **Helm chart (`deploy/helm/ai-pool`, v0.2.0):** PostgreSQL como templates **nativos**
  (StatefulSet + PVC + Service + Secret, imagem oficial `postgres:16-alpine`; senha auto-gerada
  e persistida via `lookup`; `helm.sh/resource-policy: keep` no PVC). App Deployment com
  RollingUpdate maxSurge 1/maxUnavailable 0, securityContext endurecido (runAsNonRoot,
  readOnlyRootFilesystem, drop ALL caps, seccomp), probes startup/liveness (`/healthz`)/
  readiness (`/readyz`), KEK+pepper montados como arquivos `0400` em `/etc/aipp`,
  checksums de config/secret como annotations para rollout. Ingress com annotations SSE
  críticas (`proxy-buffering: off`, timeouts 3600s). NetworkPolicy deny-all opcional.
  ESO opcional (2 ExternalSecrets: DATABASE_URL e app-secrets).
- **Migrations como Job hook:** Job `post-install,post-upgrade` (weight -5,
  `before-hook-creation`) com init container `wait-for-db` (pg_isready) e container rodando
  `aipp --migrate-only` (migrations do embed.FS; golang-migrate com advisory lock — idempotente
  e concurrency-safe). Falha no Job marca o release como FAILED. Em `DEV_MODE=true` as
  migrations rodam no startup do app (dev apenas). Bootstrap admin via CLI
  `aipp --bootstrap-admin-username=...` (idempotente, senha ≥12 chars, env preferida a flag).
- **CronJob de partições (ADR-0022, issue #6):** `<release>-partitions` horária
  (`17 * * * *`, `concurrencyPolicy: Forbid`) rodando `/aipp --partitions-maintain` com a
  imagem do app (helper `ai-pool.image.migration`), gateado por `partitionsJob.enabled`
  (default true) em `values.yaml`.
- **CI (`.github/workflows/ci.yml`):** gates lint-test (vet, gofmt, test -race), security
  (gosec, govulncheck), docker (build + trivy HIGH/CRITICAL), helm (lint + template em 2
  cenários) → release para GHCR (`ghcr.io/hacklabr/ai-pool`) via OIDC (push main = tag
  sha-curto; tag `v*` = semver + latest) → deploy-dev (main) / deploy-prod (tags) via
  `helm upgrade --install`.

## 8. Pontos de atenção / dívidas técnicas

1. ~~Gestão de partições ausente (crítico).~~ **RESOLVIDA** (rodada R23, issue #6, 2026-12-21 —
   ADR-0022): CronJob + `aipp --partitions-maintain` garantem pré-criação e retenção por DROP.
   Pende apenas `ReprocessDeadLetter` (fora do escopo da #6); edge de rows órfãs na DEFAULT
   capturado na issue #84.
2. **Auditoria com cobertura parcial.** `auditRepo.Append` só é chamado em convites
   (`admin/invite.go:134`, `admin/invitations.go:103,172,206`). CRUDs de users/providers/
   keys/models/tokens **não** gravam em `audit_log`, embora a tela de auditoria exista.
3. **Rate-limit do login não usa o limite configurado.** `main.go:173` chama
   `SetLimit("login_ip:_default", 10, 10)`, mas o handler usa escopo `"login_ip:"+ip`
   (`admin/login.go:110`) — buckets por IP herdam os defaults globais (burst 10, 60/min),
   não os 10/min pretendidos.
4. **Fail-open no decryptor em produção.** `buildDecryptor` (main.go:733-750): se a KEK falha
   ao carregar, faz fallback para `IdentityDecryptor` com apenas `logger.Error` — em prod o
   correto seria falhar o startup. Idem `buildEncryptor` retornando nil silenciosamente.
5. **providerSlug vazio no failover.** `failover/wrapper.go:89` passa `providerSlug := ""` ao
   chain, então o ParserRegistry sempre cai no `DefaultErrorParser` e a métrica
   `aipp_failover_attempts_total` fica com label `provider="unknown"`.
6. **Caminho de produção não grava `token_id` em usage_logs.** `RecordProxyUsage`
   (proxy/usage.go:90-126) omite o token — `token_id=0` em todos os registros do caminho
   failover; o campo vira inútil para auditoria por token.
7. **`/readyz` não checa dependências.** `proxy/server.go:179-183` retorna sempre 200;
   comentários no values.yaml e em `db.go` afirmam que readiness checa DB — divergência
   doc/implementação.
8. **Documentação do hook de migrations desatualizada.** `values.yaml:10,350` e
   `migrations/README.md:21` dizem "pre-install/pre-upgrade"; o template foi corrigido para
   `post-install,post-upgrade` (migration-job.yaml:1-36).
9. **Beego residual.** Placeholder controller + `conf/app.conf` sem rotas reais — dependência
   e superfície sem função (composeHandler passo 4, main.go:820-821).
10. **Encryptor/Decryptor duplicados.** `buildEncryptor` e `buildDecryptor` constroem duas
    instâncias independentes de `AESGCMCrypto` com a mesma KEK (main.go:755-770) — rotação
    futura teria que atualizar ambas.
11. **Perda silenciosa aceita em dead-letter.** Se o InsertDeadLetter também falha, o erro é
    descartado (`_ = dlErr`, usage/collector.go:179-183).
12. **Estado volátil por design (single-réplica).** LRU, afinidade, sessões, rate-limits, a
    view de cota, a contagem de leituras `no_plan` do poller e o em-voo/ocupação do `KeySlots`
    (§4b — a primeira rajada após o restart reaprende o limite) se perdem em restart (LRU mitigado
    por seed/flusher; sessões exigem re-login; contadores do auto-disable zeram; a view de cota
    nasce vazia e é populada na primeira rodada do poller, imediata após o boot — até lá o painel
    lê sob demanda e a escolha de chave cai no LRU; a chave sem plano precisa de mais duas
    rodadas para sair do pool). ROADMAP prevê Redis (Opção B) para ≥2 réplicas.
13. **Comentários mistos em chinês** em `cmd/aipp/main.go:337` e
    `internal/routing/auto_disable.go:36` — resíduo de geração, fora do padrão PT-BR.
14. **Z.ai pode derrubar a conexão em vez de responder** ao bater no limite de concorrência
    (relatos de clientes no endpoint Anthropic): chega ao pool como erro de rede, sem corpo para
    o detector da §4b classificar, e segue o caminho de hoje (conta para o limiar). Fora do
    escopo da R18; cobrir exige amostras reais do endpoint OpenAI-compatível.
