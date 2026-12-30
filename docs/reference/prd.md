# PRD — AI Provider Pool (documento vivo)

> Criado em: 2026-08-13 · Última revisão: 2026-12-30 (round R29 — popover acessível de renovação das cotas; round R28 — reconciliação dos contadores Kimi zerados com a mesma janela legada; round R27 — mesclagem das janelas Kimi nova e legada; round R26 — colunas fixas de cota 5h/semanal/mensal e ações OOB; round R25 — tabela compacta de chaves, menu de ações e revelação de indisponíveis; round R24 — hotfix #87: RF-23 grava `baseURL` = `<pool>/api` no configure-opencode; round R20 — script de configuração do cliente a partir de conta existente; requisições simultâneas RF-20 a RF-22 e cota mensal da assinatura Kimi em revisões anteriores)
> Regra: doc desatualizado é corrigido ou marcado como obsoleto — nunca deixado apodrecendo em silêncio.
> Documento vivo de referência: descreve **como o produto é hoje**, derivado do código.
> Fontes: `README.md`, `DECISIONS.md`, `ROADMAP.md`, `internal/`, `web/`, `migrations/`.

## 1. Propósito e público

O **AI Provider Pool** é um **proxy/load-balancer de LLMs compatível com a API
OpenAI**. Em vez de cada pessoa usar sua própria chave de provedor (ou
compartilhar chaves por mensageiro), todos os clientes OpenAI-compatible apontam
para **um único endpoint**. O pool balanceia carga entre chaves, faz failover
transparente, aproveita o cache de contexto dos provedores (economia real de
tokens) e governa quem usa o quê.

**Público:** ~30 usuários internos (Hacklab), sem SLA duro. Dois papéis:
`admin` (gestão completa) e `user` (autoatendimento de tokens e visão do próprio uso).

**Stack:** Go + PostgreSQL 16 · proxy em `net/http` puro (SSE via `http.Flusher`) ·
admin server-rendered (`html/template` + HTMX + Alpine + ECharts) · pgx v5 ·
golang-migrate · Helm chart com PostgreSQL embutido · imagem distroless nonroot.

## 2. Requisitos funcionais

### RF-01 — Pool de provedores, modelos e chaves com failover
- CRUD de **provedores** (nome, slug único por org, `base_url` com SSRF guard,
  `api_spec` ["openai" default], override global de User-Agent, ativo/inativo).
- CRUD de **modelos** por provedor (nome real, display name, `context_window`,
  `output_limit`, modalidades ["text","image"], ativo/inativo).
- CRUD de **chaves** por provedor (rótulo + valor cifrado na escrita; valor jamais
  retorna pela UI), com override de User-Agent por chave.
- **Roteamento por request:** modelo → provedor ativo → chave, selecionando:
  1. **Afinidade de cache de contexto** — header `X-Session-Id`/`X-Conversation-ID`
     preferido; fallback hash SHA-256 do prefixo normalizado das mensagens
     (hash nunca logado/persistido). TTL 30 min, máx. 50 entradas/usuário.
     Afinidade vence a cota: sessão existente continua na chave lembrada mesmo
     que a leitura da cota a dê como cheia.
  2. **Sessão nova: folga na cota real** (RF-16) — entre as chaves habilitadas, as
     que constam com janela estourada ficam fora e ganha a de maior folga na
     última leitura em memória (sem I/O); o **LRU** (least-recently-used) é o
     desempate e o plano B (sem leitura fresca, todas cheias ou interruptor
     desligado). Nenhuma chamada de rede ou banco entra na escolha.
- **Failover transparente** entre chaves do mesmo provedor em 401/403/429/5xx/
  erro de rede/timeout; **não** faz failover em 400/404/413 nem após o primeiro
  chunk útil do stream. Backoff 200 ms–5 s com full jitter (`crypto/rand`).
  **Exceção — recusa de concorrência** (RF-20/RF-21): quando o corpo da recusa
  indica limite de requisições simultâneas, a chave não é penalizada e a
  requisição **espera a vaga em vez de migrar** — na própria chave, se tem
  afinidade; na fila do provedor, se é sessão nova e todas estão ocupadas.
- Resposta inclui header `X-Context-Cache: HIT|MISS`.

### RF-02 — Proxy OpenAI-compatible
- Endpoints `/v1/*` e `/api/*` com Bearer `sk-aipp-...`; body original preservado
  byte a byte (sem re-serialização); streaming SSE com 3 timeouts (first-byte,
  idle-chunk, overall — configuráveis; **defaults atuais no código: 5 min / 3 min /
  0**). Overall `0` significa **sem teto absoluto**, para não cortar respostas
  longas que continuam ativas; um valor positivo mantém o teto total opcional.
  Após o commit, overall positivo, idle ou erro de leitura produzem um evento
  `data: {"error":{...}}` + `data: [DONE]`, com códigos fixos
  `stream_overall_timeout`, `stream_idle_timeout` ou `stream_interrupted`, sem
  expor o erro do provedor nem fabricar `finish_reason=stop`.
- Erros do provedor são **repassados no formato original** (ex.: 429 dispara
  retry do SDK OpenAI); erros do proxy seguem o formato OpenAI
  (401 token, 400 body, 413 payload, 404 modelo, 503/502 indisponibilidade).
- Limite de body: 10 MB (configurável).

### RF-03 — Auto-disable e reativação de chaves
- **5 erros em janela de 2 min** → chave vai para `auto_disabled` (threshold/janela
  configuráveis), com motivo classificado (`quota_exceeded`, `rate_limited`,
  `error_threshold`, `auth_failed`, `parse_failed_retry`; `no_plan` vem da
  leitura da cota — RF-18).
- **Recusa por limite de requisições simultâneas não conta** para o limiar nem
  dispara a espera progressiva (RF-20): a chave fica alguns segundos em
  resfriamento e, com a fila de espera ligada, marcada como ocupada até a vaga
  abrir (RF-21).
- **Cota mensal da assinatura (Kimi, #72):** a recusa 429 cujo texto é
  "monthly usage limit" indica um teto que a API de uso **não expõe** (as
  contas do pool só informam as janelas 5h e 7d). Em chave com a **data de
  renovação do plano** (`plan_renewal_date`) preenchida, a chave vai para
  `auto_disabled` com motivo `quota_monthly` e `disabled_until` = próxima
  renovação (`disabled_until_source: plan_renewal`; auditoria com
  `limit_layer: monthly`) — sem espera progressiva e sem correção pela leitura
  (RF-15/RF-17 não a devolvem; o scheduler a devolve na data). Sem a data, vale
  o comportamento anterior (abaixo) e a chave recebe a dica "cota mensal sem
  data de renovação do plano", que o painel transforma em aviso (RF-05). Os
  textos reais das janelas do Kimi também são reconhecidos: "weekly (7-day)
  usage limit" → `weekly`; "5-hour usage limit" → `window_5h`.
- **Parse da mensagem de erro do provedor** (registry de parsers por provedor)
  para extrair a data de liberação de cota → `disabled_until`. Essa data é
  **provisória** (auditoria `disabled_until_source: error_text`).
- Se o parse falha: backoff crescente 1m/5m/15m/1h/6h/24h por ciclo consecutivo
  (`disabled_until_source: backoff`).
- Em provedores com leitor de cota (`api.z.ai`, `api.kimi.com`), a data de
  desbloqueio vem da **renovação real** da janela esgotada, lida fora do
  caminho do request após a transição vencer o CAS (RF-15); o parse e a espera
  progressiva ficam como data provisória e plano B. A chave também pode sair do
  pool **antes do primeiro erro**, pela leitura periódica da cota (RF-17).
- **Reativação dupla:** scheduler a cada 30 s (`FOR UPDATE SKIP LOCKED`) +
  reativação lazy no próximo request; LRU store notificado. **Exceção:** o motivo
  `no_plan` (RF-18) fica com `disabled_until` NULL — nem o scheduler nem a
  reativação lazy devolvem a chave enquanto a conta não tiver plano.
- Admin pode **force-disable/force-enable** (`manual_disabled` ignora `disabled_until`);
  o force-enable é recusado (409) quando a leitura da cota diz `no_plan` (RF-18).
- **Teste de chave sob demanda** (`POST /keys/{id}/test` e `/keys/test-all`):
  chamada real `chat/completions` com `max_tokens=1` e sem `temperature`
  (provedor aplica o default); 200 reabilita, 401 marca `auth_failed`; 403
  marca `auth_failed` EXCETO quando o corpo indica limite concorrente
  transitório (ex.: "concurrent request limit") — não altera o status, apenas
  reporta; o mesmo vale para 429 de concorrência, pelo detector compartilhado
  com o roteamento (RF-20); 429 de cota marca `quota_exceeded` com
  `Retry-After` (ou 1 h como fallback), data também corrigível pela leitura da
  cota (RF-15); 429 de **cota mensal da assinatura** com data de renovação do
  plano preenchida marca `quota_monthly` com a próxima renovação (#72).
  data também corrigível pela leitura da cota (RF-15).

### RF-04 — Tokens de API para usuários (`sk-aipp-...`)
- Formato `sk-aipp-<key_id 8>-<secret 48>`; valor completo exibido **uma única vez**.
- Persistido apenas `key_id` (lookup O(1)) + `token_hmac` (HMAC-SHA256 com pepper
  externo); revogação soft (`revoked_at`), expiração opcional, `last_used_at`.
- Usuário lista/cria/revoga **seus** tokens (anti-IDOR por escopo de sessão);
  admin lista/revoga/exclui tokens de qualquer usuário.
- Validação com **DB hit por request** (revogação instantânea); usuário
  desabilitado perde acesso imediatamente.

### RF-05 — Painel admin (server-rendered)
- Telas: login (multi-step com slots MFA/OAuth reservados), dashboard, usuários,
  detalhe de usuário, provedores, modelos, chaves (tabela compacta com 4 estados visuais + selo
  **"ocupada"** com requisições em curso e na fila + campo **"espera máxima por
  vaga"** por chave, RF-21 + menu **"Ações"** com "Desativar" também em chave
  auto-desativada, RF-22 + force enable/disable + motivo **"cota mensal da assinatura
  esgotada"** com a data de renovação do plano e aviso "⚠ sem data de renovação
  do plano" quando falta a âncora (#72) + colunas fixas de cota **5h**, **Semanal**
  e **Mensal** por chave, com percentuais, quatro faixas de cor e motivo acessível,
  carregadas por uma única leitura sob demanda — RF-14), tokens, meus tokens, meu uso, auditoria.
- **Visualização de chaves:** a tabela omite inicialmente chaves `manual_disabled`
  e `auto_disabled` por `no_plan`; o controle **"Mostrar indisponíveis (N)"**
  revela essas linhas sem excluir registros nem alterar seu estado. Chaves
  auto-desativadas por outros motivos continuam visíveis.
- RBAC `admin`/`user`: `/web/admin/*` e `/api/web/admin/*` exigem role admin;
  `/web/me/*` e `/web/dashboard` para qualquer role (user vê só o próprio uso).
- Sessão cookie `aipp_sess` HttpOnly + SameSite=Lax + Secure (prod), TTL 12 h;
  CSRF double-submit (`aipp_csrf` + header `X-CSRF-Token`).
- Login com rate limit por IP e **timing equalization** (hash Argon2id
  fake para usuário inexistente — anti-enumeração).
- Admin **não pode desabilitar a si mesmo** (anti-lockout).

### RF-06 — Convites com setup automático de cliente
- Admin cria convite informando só o username; recebe **comando de setup único**:
  `curl -fsSL <url>/invite/<token> | bash`.
- Token `inv-<prefixo 8>-<segredo 32B>`; DB guarda só SHA-256; uso único;
  expiração 24 h; revogável/excluível.
- `GET /invite/{token}` retorna o **mesmo script** para token válido/inválido/
  usado/expirado (anti-enumeração); `POST .../accept` rate-limitado (5/15 min/IP).
- Aceite (transação `SELECT ... FOR UPDATE`): cria usuário (senha Argon2id,
  mín. 12 chars) + token `sk-aipp-...` (nome "opencode") e retorna catálogo de
  modelos ativos (com modalidades e bloco `limit` context/output no schema OpenCode).
- O script configura automaticamente **OpenCode** (`~/.config/opencode/opencode.json`)
  e/ou **MiMo-Code** (`~/.config/mimocode/mimocode.json`) com o provider `llm-pool`.

### RF-07 — Registro de uso e dashboard
- **Coletor assíncrono não-bloqueante:** canal de 10.000 eventos; flush a cada
  100 eventos ou 1 s; descarta com métrica de drop se cheio; **dead-letter table**
  em falha de insert (reprocessável).
- `usage_logs` **particionada mensal** (tokens prompt/completion/cached/total,
  latência, status, error_class, IP, UA; `cost_usd` nullable pavimentado).
- **Rollup job** agrega `usage_logs` → `usage_rollups` (bucket horário,
  upsert idempotente, execução a cada 1 min no código atual) para dashboard em ms.
- Dashboard admin: KPIs (requests, tokens por tipo, **cached_tokens** como KPI de
  economia, erros) + 3 gráficos ECharts, janela from/to (default 7d), group by
  user|provider|model — consulta somente rollups. Usuário comum vê "meu uso".
- **Painel de Estatísticas** (`/web/admin/usage`, admin): filtros combinados
  (período com presets e clamp de 90d, usuário, **chave de provedor**,
  provedor, modelo) sobre `usage_logs` DIRETO — os filtros por chave/modelo
  não existem como dimensão de `usage_rollups`. KPIs + série temporal
  (hour ≤ 48h, day acima) + breakdowns por user|key|model|provider.
  Índices: `idx_usage_logs_key_time` (202608141000),
  `idx_usage_logs_model_time` (202609281000).
- **Exibição de tokens em milhões ("MTokens")**: KPIs, tabelas e eixos do
  Dashboard, do Painel de Estatísticas, do detalhe do usuário e do "Meu uso"
  mostram tokens em milhões (uma casa decimal abaixo de 10 M, inteiro acima,
  arredondamento meio para cima), com o valor exato no `title`/tooltip.
  Requisições, erros e latência continuam inteiros.

### RF-08 — Rate limiting
- Token bucket in-memory; **60 req/min por token** (burst 10; configurável);
  429 + `Retry-After`; hit de limite registrado no usage log (error_class
  `rate_limit`).
- Login admin: rate limit por IP (10/min configurado, ver doc-bug sobre o escopo
  não estar efetivo); aceite de convite: 5/15 min por IP.
- Tabela `rate_limits` persiste **configuração** por escopo (global/org/user/token);
  a contagem fica fora do DB (sem write amplification no hot path).

### RF-09 — Auditoria
- `audit_log` **append-only** por convenção de aplicação (só `Append`/`List` no
  repositório; enforcement por GRANTs de banco é responsabilidade de IaC, não
  aplicado na migration); tela admin com filtros e JSON paginado.
- **Cobertura atual:** ações de convites e as transições de chave
  (`provider_key.auto_disable`, `.manual_disable`, `.manual_enable`,
  `.reactivate`, `.test_disable`, `.test_enable`, `.quota_adjust`) gravam
  auditoria. CRUDs de
  usuários/provedores/chaves/modelos/tokens ainda não auditam (dívida conhecida).

### RF-10 — Saúde e operação
- `/healthz` (liveness) e `/readyz` (hoje sempre 200 — não checa dependências);
  graceful shutdown (drena streams; deploys RollingUpdate zero-downtime);
  `/metrics` Prometheus **gateado** por `ENABLE_METRICS` (instrumentação sempre
  ativa — 8 métricas).
- Bootstrap de admin via CLI one-shot idempotente (`aipp --bootstrap-admin-...`,
  senha ≥ 12 chars); migrations via `aipp --migrate-only` (Helm post-install Job).

### RF-11 — Sincronização automática do catálogo de modelos
- Job periódico in-process (pacote `internal/modelsync/`, padrão RollupJob)
  consulta `GET {base_url}/models` de cada provedor ativo (1 chave usável,
  Bearer decriptada, timeout ~30 s por provedor) e reconcilia a tabela `models`.
- Reconciliação **fail-safe** (ADR-0015): provedor OK → adiciona novos (ativos,
  só com nome), reativa os que retornaram, **desativa** os ausentes; provedor
  indisponível/sem chave/resposta inválida → **nenhuma alteração**.
- **Nunca deleta** linhas; **nunca sobrescreve** enriquecimento manual
  (`context_window`, `output_limit`, `modalities`, `model_pricing`,
  `model_aliases`) de modelos existentes.
- CLI idempotente `aipp --sync-models` (padrão `--migrate-only`) roda uma
  rodada e sai: exit 0 mesmo com provedores falhando (fail-safe); exit 1 só em
  falha estrutural (DB indisponível, KEK ilegível). Executado pelo Helm Job
  após as migrations — instalação nasce com o catálogo populado.
- Intervalo via env `AIPP_MODEL_SYNC_INTERVAL` (Go duration, default 6h;
  `0` desativa o job periódico). Sync inicial assíncrono no boot (fail-open,
  nunca bloqueia readiness).
- **Catálogo público de especificações** (ADR-0017, `internal/modelsdev/`):
  fetch de `https://models.dev/api.json` (mesma fonte que o OpenCode usa)
  1x por rodada de sync, com `context_window`/`output_limit`/`modalities`/
  `reasoning_options` por model-id — lookup global com prioridade para
  provedores de primeira parte (zai/kimi/moonshotai). Modelo novo presente
  no catálogo nasce já configurado; existente com campo vazio recebe
  backfill (`ModelRepo.BackfillSpecs`). Fetch indisponível → sync segue sem
  enriquecimento (fail-safe; próximo tick tenta de novo).
- **Variações de reasoning effort** (ADR-0017): `reasoning_options`
  persistido em `models.reasoning_options jsonb` (ex.: `["low","high","max"]`)
  e exposto ao OpenCode como `variants` com `reasoningEffort` — o cliente
  envia como parâmetro `reasoning_effort` do request; o proxy permanece
  byte-passthrough (sem IDs sintéticos).
- A invariante ADR-0015 vale também para o dicionário: **só preenche campo
  vazio (nulo), nunca sobrescreve** (garantida no próprio SQL via
  `COALESCE`/`CASE`). O relatório de sync contabiliza `enriched` por provedor
  (log, CLI, resumo do botão admin).

### RF-12 — Listagem agregada de modelos
- `GET /v1/models` e `GET /api/models` autenticados pelo mesmo middleware do
  proxy (Bearer `sk-aipp-...`; sem token → 401), respondendo a partir do
  **catálogo local** (modelos ativos de provedores ativos da organização).
- Formato OpenAI: `{"object":"list","data":[{"id","object":"model","created",
  "owned_by":<provider slug>}]}`, com dedup por nome (primeiro provedor ativo
  vence — mesma precedência do hot path).
- Variante `?format=opencode`: mapa no schema OpenCode V1
  (`provider.models.{id} = {name, modalities?, limit?}`), mesmo formato do
  aceite de convite (lógica compartilhada em
  `internal/adapters/httpserver/modelcatalog`).
- Variante `?format=opencode-v2` (ADR-0018): mapa no schema OpenCode V2
  (`providers.models.{id} = {name, capabilities?, limit, variants?}` —
  `capabilities` com tools/input/output/reasoning e `variants` como array de
  `{id, settings}`). O aceite de convite retorna os dois mapas (`models` e
  `models_v2`).

### RF-13 — Script de atualização do cliente OpenCode
- Rota pública `GET /setup/update-models.sh` (admin mux, junto a `/invite`)
  serve script bash (`curl | bash`) com `set -euo pipefail`, exigindo `jq`.
- O script lê `$OPENCODE_CONFIG` ou `~/.config/opencode/opencode.json` e
  detecta o layout do provider `llm-pool` pelo próprio arquivo (ADR-0018):
  **V2** (`providers`/`settings`) ou **V1** (`provider`/`options`). Extrai
  `apiKey`/`baseURL` do caminho correspondente (ausentes → mensagem amigável
  instruindo rodar o instalador), faz backup
  (`opencode.json.bak-<timestamp>`), chama
  `GET {baseURL}/models?format=opencode-v2` (layout V2) ou
  `?format=opencode` (layout V1) e reescreve **apenas** a chave `models` do
  provider via jq, preservando todo o restante da configuração. Nunca ecoa o
  token. Fail-safe: só grava se o payload for um mapa de modelos não-vazio
  (rejeita a lista OpenAI de servidores sem suporte ao format pedido) —
  nunca produz um `opencode.json` inválido.
- **Migração V1→V2 (ADR-0018):** config V1 com OpenCode V2 instalado
  (major ≥ 2 via `opencode --version`) tem o provider migrado para o layout
  nativo V2 na mesma execução: todas as `options` viram `settings`
  (preservando customizações como `headerTimeout`), `npm` → `package`
  nativo V2, modelos no schema V2 e entrada V1 removida. Pool sem suporte a
  `opencode-v2` → fallback para o fluxo V1 sem migrar; OpenCode V1 ou
  versão indetectável → layout V1 mantido.

### RF-14 — Leitura da cota real por chave
- Os planos usados pelo pool (Z.ai GLM Coding Plan, Kimi Code) expõem uma **API
  de uso** autenticada pela própria chave do plano. O pool lê essa API por
  chave (`internal/quota`, porta `domain.QuotaReader` em
  `internal/domain/quota.go`) e guarda uma **fotografia** por chave
  (`domain.QuotaSnapshot`): as janelas que o provedor informar (nos planos do
  pool, em 2026-12-14: 5h e semanal), normalizadas em `5h`/`weekly`/`monthly`/
  `other` (rótulos "5h", "semanal", "mensal", "MCP Tools" ou a duração por
  extenso — `monthly` é tratada caso o provedor a envie, mas não apareceu nas
  respostas reais), % usado (0..100; ausente quando o provedor não informa —
  nunca 0%), data da renovação, unidade e valores usado/total/resto quando
  informados, nome do plano (Z.ai) e horário da leitura (ADR-0019).
- **Hosts com leitor** (`internal/adapters/providerquota`, tabela FIXA host →
  URL de uso; qualquer outro host → `not_supported`, sem decifrar nem chamar
  rede): `api.z.ai` → `GET https://api.z.ai/api/monitor/usage/quota/limit`
  (envelope `{code, success, msg, data}`; janelas `TOKENS_LIMIT`,
  `CREDIT_LIMIT`, `TIME_LIMIT`; na resposta real só `CREDIT_LIMIT`, 5h e
  semanal, `nextResetTime` em milissegundos, `data.level` = nome do plano);
  `api.kimi.com` → `GET https://api.kimi.com/coding/v1/usages` (resposta real
  híbrida: `usages.limit_5h`/`limit_7d` — sem `limit_month_total` nas contas
  do pool — junto com o formato antigo `usage` + `limits[]`; as janelas novas
  prevalecem por tipo, exceto 5h/semanal nova com percentual 0 e legado do mesmo
  tipo com percentual positivo: se ambos os resets existirem e divergirem no
  máximo 2 segundos, a janela legada é usada inteira; reset ausente ou divergente
  mantém a nova, e mensal/outros nunca fazem essa troca. O formato antigo preenche
  os demais tipos ausentes, mas uma semanal legada zerada não é acrescentada a um
  plano novo sem semanal; se positiva, continua preenchendo. Quando `usages` não
  rende nenhuma janela, o legado é usado sozinho e integralmente, inclusive zeros
  e duplicatas). A chave vai só no
  header `Authorization: Bearer`, é zeroizada depois da leitura e é removida de
  qualquer mensagem de erro ecoada pelo provedor.
- **Falhas classificadas** (`domain.QuotaErrorKind`, mesmos valores do rótulo
  `result` da métrica): `not_supported`, `auth_failed` (HTTP 401/403; na Z.ai
  também envelope com `code` 1001–1004, 401 ou 403; na Kimi também um objeto
  `error` de credencial/permissão dentro de um 200), `provider_error`,
  `malformed_response` (nenhuma janela legível, corpo inválido ou grande
  demais), `network_error` e `no_plan` — a conta não tem plano de código ativo
  (payload vazio `{}` com HTTP 200 na Kimi; Z.ai: HTTP 200 com `code:500` e msg
  "…coding plan"), a chave autentica, não há cota para ler: é a única classe que
  desativa a chave (RF-18), não resposta malformada. Formato desconhecido é erro
  explícito, nunca zero.
- **Painel:** cada linha tem UM loader sob demanda (HTMX `hx-trigger="load"`,
  `hx-swap="none"`) para `GET /web/admin/keys/{id}/quota` (sessão + papel admin,
  grupo de páginas); `?refresh=1` ignora a última leitura em memória. Uma leitura
  atualiza por OOB as células fixas `key-quota-{id}-5h`, `-weekly`, `-monthly`,
  as ações de cota no menu e o retorno. Cada célula mostra somente o percentual
  arredondado a uma casa (`role="meter"`), sem barra, créditos, plano ou horário:
  verde <70%, amarelo ≥70% e <85%, laranja ≥85% e <95%, vermelho ≥95%. A faixa usa
  o número ARREDONDADO. A partir de 100%, a renovação aparece abaixo do percentual.
  Toda célula com percentual e `ResetAt` também oferece um popover no hover e no
  foco (inclusive toque móvel), com o nome da janela, data/hora absoluta e tempo
  relativo (`renovação pendente` quando a data já venceu). O percentual mantém
  `role="meter"`, entra na ordem de teclado e usa `aria-describedby` para um
  `role="tooltip"` com ID único por chave/janela; sem `ResetAt`, não há foco extra
  nem tooltip. A resposta OOB substitui célula e tooltip juntos (R29).
  Ausência de percentual ou de janela mostra `—`, nunca 0%, com motivo em
  `title`/`aria-label`; MCP Tools e janelas `other` não entram no view-model nem no
  HTML. Erros aparecem de forma acessível nas três células e no menu, com tom
  (`warning` quando pede ação — autenticação recusada ou erro do provedor; `muted`
  quando não há o que fazer — provedor sem leitura):
  "sem leitura de cota para este provedor", "autenticação recusada pelo
  provedor", "resposta do provedor não reconhecida", "falha de rede", "sem plano
  de código ativo no provedor" (RF-18) e, no erro do provedor,
  "erro do provedor: <motivo>" — a mensagem dele, já sanitizada e sem a chave,
  truncada em 80 runas; sem mensagem, "provedor indisponível". Nunca 0%.
  Sem DB, o fragmento diz "leitura de cota não configurada".
- **Antecipar renovação (gift reset, Z.ai):** quando a leitura de uso é da Z.ai
  e há reset bancado disponível para a janela 5h ou semanal (endpoint
  `customer-package-reset/list` do provedor), o menu **"Ações"** mostra **"Reset
  bancado 5h"** ou **"Reset bancado semanal"**, que consome o gift
  (`POST /api/web/admin/keys/{id}/quota/gift-reset`, sessão + CSRF + papel admin,
  `hx-swap="none"`) e zera a janela na hora, antecipando a renovação natural — o
  desfecho vai no menu e a resposta OOB relê as três colunas, o retorno e as ações.
  A escolha do registro é do SERVIDOR (o gift mais próximo
  de expirar entre os disponíveis; a UI nunca manda `recordId`). O botão fica
  desabilitado com a janela fresca (folga ≥ 95% — o gift é não-renovável e
  expira) e ganha tom de urgência quando expira em menos de 1 h. Após o consumo,
  se a chave estava `auto_disabled` por `quota_exceeded` e não sobrou janela
  esgotada, ela é reativada pela mesma guarda da reativação manual (`no_plan`
  recusa); o consumo é auditado (`provider_key.gift_reset_use`). Provedores sem
  reset bancado (Kimi) não mostram o botão nem consultam a listagem.
- **Linha de chave (RF-14/#60/R25–R26):** a identificação e o uso ficam em colunas
  compactas; a célula de estado apresenta o selo e, para `auto_disabled`, a
  data de retorno ("↻ volta …", "↻ reativação pendente", ou "sem data de
  reativação agendada"), além do motivo em PT-BR (`keyDisabledReasonLabel`:
  "cota do plano esgotada", "sem plano de código ativo", "autenticação
  recusada", "desativada manualmente"…). As operações ficam no menu **"Ações"**.
  O item **"Ler cota novamente"** relê uma chave sem reload; o botão global
  **"Atualizar cotas"** relê todas (`?refresh=1`, sem testar conexões) usando os
  loaders permanentes; **"Testar todas"** grava uma flag
  (`sessionStorage`) que faz a página recarregar já com a cota nova de cada
  chave. A **legenda de estados** ("Estados:" com os selos Ativa / Manual /
  Auto-desativada e as explicações) usa apresentação compacta e quebrável
  (`.c-key-legend`).
- **Última leitura em memória** (`store.MemoryQuotaView`, porta
  `domain.QuotaView`): `Put` só substitui por leitura mais recente; `Get` é
  O(1), sem I/O — pode ser consultada no caminho da escolha de chave. Perde-se
  a cada restart. O painel reaproveita a leitura por até
  `AIPP_QUOTA_SNAPSHOT_TTL` (15m; `> 0` — a orientação de operação é mantê-la
  acima do intervalo da leitura periódica); cada leitura tem no máximo
  `AIPP_QUOTA_READ_TIMEOUT` (8s; > 0 — o mesmo limite vale no serviço, no
  leitor HTTP e na resolução do corretor de desbloqueio).
- **Métrica** `aipp_quota_reads_total{source,result}` (`source` em
  `zai|kimi|unknown`; `result` = `ok` ou a classe do erro — `not_supported`,
  `auth_failed`, `provider_error`, `malformed_response`, `network_error`,
  `no_plan`): uma por tentativa — painel, leitura periódica (RF-17) e correção
  do desbloqueio (RF-15).
- A **estimativa local** do uso do plano (rodadas R02–R04: ciclo do plano,
  calibração empírica, subutilização) continua existindo, inclusive para
  provedores sem leitura; a leitura real é o complemento, não a substitui.

### RF-15 — Data de desbloqueio pela leitura da cota
- Toda desativação por cota grava uma data **provisória**: a parseada do texto
  do erro (`disabled_until_source: error_text`), a espera progressiva
  (`backoff`) ou, no teste de chaves, `Retry-After`/1 h. Depois que a
  transição vence o CAS, o `routing.QuotaUnlockCorrector`
  (`internal/routing/quota_unlock.go`) dispara — **sem esperar o request** —
  uma resolução em segundo plano (`context.WithoutCancel` + timeout de
  `AIPP_QUOTA_READ_TIMEOUT`, semáforo de 16 slots; cheio → pula com log de
  depuração). Vale para o auto-disable do motor (`AutoDisableManager.RecordError`)
  e para o 429 do teste de chaves (`admin/key_tester.go`) — mesma instância.
- A resolução (`quota.Resolver` → `Service.ReadKeyByID`, sempre leitura nova →
  `QuotaSnapshot.BlockedReset`) devolve, entre as janelas com % usado ≥ 100 e
  renovação futura, a **renovação mais tardia**. Precedência: **leitura da API >
  texto do erro > espera progressiva**. Data no passado ou acima de 35 dias é
  ignorada; falha na leitura (provedor sem leitor, autenticação recusada,
  rede, chave não carregada) mantém a data provisória — nunca pior que o
  comportamento anterior, e nenhum erro propaga para o request.
- Data aceita e diferente da provisória → `KeyRepo.AdjustAutoDisabled`
  (`UPDATE` só em chave `auto_disabled`: motivo `quota_exceeded`, data, dica
  RFC3339 UTC) + evento de auditoria próprio `provider_key.quota_adjust`
  (`trigger: quota_api`, `previous_reason`, `previous_disabled_until`,
  `disabled_until`, `limit_layer`); a desativação original não é reescrita.
- Interruptor `AIPP_QUOTA_UNLOCK_ENABLED` (ligado; desligado = só a data
  provisória vale até a reativação).
- **Fora da correção (#72):** o motivo `quota_monthly` (cota mensal da
  assinatura Kimi, janela não exposta pela API de uso) não é agendado nem
  ajustado — a data é a próxima renovação do plano por construção (RF-03).

### RF-16 — Escolha de chave pela folga em sessão nova
- Só o motor muda (`internal/routing/engine.go`, `SetQuotaView`): a escolha
  consulta a view em memória — **nenhuma chamada de rede ou banco** entra no
  caminho. **Afinidade vence folga**: sessão existente continua na chave
  lembrada mesmo que a leitura a dê como cheia; se a chamada falhar por cota, o
  failover existente resolve e RF-15/RF-17 agem.
- **Sessão nova** (depois de errar a afinidade), entre as chaves utilizáveis e
  não excluídas (já tentadas no failover):
  1. Leitura **fresca** (idade ≤ `AIPP_QUOTA_SNAPSHOT_TTL`) e com percentual;
     sem nenhuma → LRU de antes.
  2. **Cheias** = alguma janela com % usado ≥ `AIPP_QUOTA_SELECT_SKIP_PCT`
     (100; 50..100) → ficam fora da escolha, do LRU e do fallback final. Se
     **todas** constarem cheias, o filtro é ignorado — o pool nunca recusa nem
     degrada um pedido por causa da leitura.
  3. Entre as abertas com leitura, ganha a de **maior folga** (100 − maior %
     usado); empate (ε = 0,01 p.p.) → LRU entre as empatadas.
  4. Se a escolha falhar (LRU sem resultado entre as empatadas ou store fora
     do contrato), cai no LRU de hoje já excluindo as cheias; falha de
     descriptografia devolve erro, como nos demais caminhos.
- Log `CONTEXT CACHE MISS` com `reason=quota` (ou `reason=lru`); depuração com
  `key_id`, folga e corte — nenhum segredo.
- Interruptores: `AIPP_QUOTA_SELECT_ENABLED` (ligado; desligado = só LRU),
  `AIPP_QUOTA_SELECT_SKIP_PCT`.

### RF-17 — Desativação antecipada por leitura periódica
- Tarefa in-process `quota.Poller` (`internal/quota/poller.go`, padrão do
  RollupJob: primeira rodada imediata, depois ticker; para no shutdown; erro de
  uma chave nunca derruba a rodada). `AIPP_QUOTA_POLL_INTERVAL` (5m; `0`
  desliga), `AIPP_QUOTA_POLL_CONCURRENCY` (4; ≥ 1 com a tarefa ligada), timeout
  por leitura = `AIPP_QUOTA_READ_TIMEOUT`.
- Cada rodada lista as chaves da organização: ignora `manual_disabled`, chaves
  de provedor inativo e de provedor sem leitor; lê as demais em paralelo e
  **alimenta a view** (mantém o painel e RF-16 frescos). Sobre a leitura:
  - Chave **ativa** com janela esgotada (% usado ≥ 100 e renovação futura) →
    `TransitionToAutoDisabled(quota_exceeded, renovação real, contadores
    atuais da chave)` **antes do primeiro erro** → `aipp_keys_disabled_total`
    + `aipp_quota_poll_disables_total` → auditoria `provider_key.auto_disable`
    com `trigger: quota_poll` (motivo, data, `limit_layer` no vocabulário de
    `ClassifyLimitLayer`, `window_kind`, `source`, `read_at`) →
    `LRUStore.OnKeyDisabled`.
  - Chave `auto_disabled` por `quota_monthly`: **nenhum ajuste** — a leitura
    não enxerga a cota mensal; a data (próxima renovação do plano) vale até o
    scheduler devolver a chave (#72).
  - Chave **auto-desativada** por `quota_exceeded` ou `parse_failed_retry`:
    leitura ainda esgotada → a data vira a renovação real (motivo
    `quota_exceeded`); leitura sem janela esgotada e motivo `quota_exceeded` →
    a data vira **agora** (só se ainda bloqueada) e o scheduler de reativação
    existente (30 s) devolve a chave. Evento `provider_key.quota_adjust` com
    `trigger: quota_poll`. O ajuste é **idempotente**: com o motivo já
    `quota_exceeded` e a data armazenada igual à renovação lida (±1 s), nada é
    reescrito nem reauditado.
  - Qualquer outra razão (`auth_failed`, `rate_limited`, `error_threshold`,
    manual), leitura recusada ou com erro → **nenhum estado muda** (no Kimi,
    uma chave comum é recusada no endpoint de uso e ainda assim conversa).
  - Exceção de regra própria: a leitura `no_plan` (conta sem plano de código)
    tira a chave ativa do pool **sem retorno agendado** na segunda leitura
    consecutiva — e a devolve quando o plano volta (RF-18, interruptor
    `AIPP_QUOTA_NO_PLAN_DISABLE`, ligado por padrão).

### RF-18 — Chave sem plano de código ativo permanece inativa
- **Regra do produto (#60):** a chave cuja conta não tem plano de código ativo
  no provedor **permanece inativa**. O caso é uma classe própria de erro da
  leitura, `no_plan` (`domain.QuotaErrNoPlan`): a chave autentica e o provedor
  respondeu, mas não há plano de onde ler cota — Z.ai: HTTP 200 com `code:500`
  e msg "…coding plan"; Kimi: corpo vazio `{}` (ou `usage`/`limits`/`usages`
  todos vazios). É a única classe de erro que desativa a chave; as demais
  (rede, provedor, formato, autenticação) não dizem nada sobre o plano.
- **Cartão sem promessa de retorno (#64):** enquanto a última leitura da chave
  for `no_plan`, o cartão substitui qualquer data persistida pelo aviso "⚠ sem
  plano de código ativo no provedor — sem reativação automática", e a data volta
  a aparecer quando a leitura fica normal, se ainda estiver gravada no banco.
- **Desativação pelo poller:** na **segunda leitura consecutiva** `no_plan` de
  chave ativa, `ApplyTestStatus(ok=false, até nil)` grava `auto_disabled` +
  motivo `no_plan` (`domain.ReasonNoPlan`) + **`disabled_until` NULL** — sem
  retorno agendado, então nem o agendador (30 s) nem a reativação lazy a
  devolvem. A contagem de leituras fica **em memória** (perdida no restart);
  qualquer outro resultado, ou a chave fora do pool, zera a sequência.
  Interruptor `AIPP_QUOTA_NO_PLAN_DISABLE` (ligado; desliga só a desativação
  automática — as guardas de ativação e a devolução continuam valendo). Auditoria
  `provider_key.auto_disable` com `trigger: quota_poll`, `reason: no_plan` e
  `consecutive`.
- **Conversão de chave com retorno agendado:** a **mesma regra** atinge a chave
  já `auto_disabled` por `quota_exceeded`, `parse_failed_retry` ou
  `quota_monthly` (#72) com data
  futura — na segunda leitura `no_plan` consecutiva, ela vira `no_plan` com
  `disabled_until` NULL. Sem isso, o agendador (que olha só a data) a devolvia
  ao pool sem plano na data e só duas rodadas depois ela sairia de novo (visto
  ao vivo nas chaves Z.ai 4, 5 e 15). A conversão é **idempotente** (quem já
  está `no_plan` não é tocada, inclusive entre réplicas), audita motivo e data
  anteriores, e `auth_failed`, `rate_limited`, `error_threshold` e
  `manual_disabled` continuam fora da regra.
- **Guardas de ativação** (sempre com leitura NOVA, `force=true`; só o
  `no_plan` positivo bloqueia — rede, provedor, formato, sem leitor ou sem
  serviço de cota deixam o comportamento de antes):
  1. **Reativação manual** (`POST /api/web/admin/keys/{id}/force-enable`):
     recusada com **409** + envelope `no_plan` ("A conta desta chave não tem
     plano de código ativo no provedor; não é possível reativá-la.").
  2. **Teste de chave** (individual e "Testar todas"): a sonda de chat
     continua, mas um resultado que **ativaria** (200) exige plano; com
     `no_plan`, a chave fica `auto_disabled` + `no_plan`, sem data, com a
     mensagem "sem plano de código ativo no provedor — chave mantida
     desativada" (auditoria `provider_key.test_disable`,
     `trigger: quota_read`).
  3. **Cadastro** (`POST /api/web/admin/keys`): a chave **é
     registrada**, mas já nasce `auto_disabled` + `no_plan`, com
     `disabled_until` NULL e a observação "Chave cadastrada, mas mantida
     desativada: a conta não tem plano de código ativo no provedor."
     (auditoria `provider_key.auto_disable`, `trigger: key_create`).
- **Devolução:** o plano voltando, a leitura periódica com folga ajusta a data
  para **agora** (motivo `no_plan` até lá) e o agendador a devolve; leitura com
  a janela esgotada vira `quota_exceeded` com a renovação real.
- **Migration** `202612141400_add_key_disabled_reason_no_plan.{up,down}.sql`:
  amplia o CHECK de `provider_keys.disabled_reason` para aceitar `no_plan`
  (o down reclassifica as linhas como `auth_failed` antes de restaurar o CHECK
  anterior).

### RF-19 — Tokens por usuário e ordenação na tabela de usuários
- A tabela de usuários (`/web/admin/users`) exibe, por usuário, os tokens
  utilizados nas **últimas 24h, últimos 7 dias e últimos 30 dias** — janelas
  **móveis** terminando agora; tokens = prompt + completion. Usuário sem
  consumo mostra `0`; separador de milhar pt-BR.
- Fonte: `usage_logs` direto (não rollups — janela móvel exata; mesma fonte
  do detalhe do usuário, da página de chaves e do painel de estatísticas) em
  **uma única consulta agregada por carga de página**
  (`QueryUserTokenWindows`: `GROUP BY user_id`, um `SUM` com `FILTER` por
  janela). Repo ausente ou erro de DB → zeros, sem 500. O contrato JSON de
  `GET /api/web/admin/users` **não muda**.
- **Ordenação por qualquer coluna** (Usuário, Role, Status, Último login,
  Criado em, Tokens 24h/7d/30d) no servidor via
  `?sort=<coluna>&order=<asc|desc>` — links puros, **funciona sem
  JavaScript**, e a ordem é compartilhável pela URL. Coluna fora da whitelist
  cai no padrão **Usuário A→Z** sem erro; `order` inválida/ausente cai em
  `asc`. Colunas numéricas e de data iniciam em `desc`; texto em `asc`.
  `Último login` vazio vai por último nas duas direções; desempate por
  Usuário A→Z. Cabeçalho com `aria-sort` e indicador ▲/▼ (`aria-hidden`) só
  na coluna ativa; Ações não é ordenável.

### RF-20 — Recusa por limite de requisições simultâneas nunca bloqueia a chave
- **Sinal de concorrência:** HTTP 403 ou 429 cujo corpo indica limite
  simultâneo — Kimi: texto "concurrent request limit" (em 403, como na
  produção, ou em 429, como na documentação oficial); Z.ai: 429 com código
  `1302` ou `3009` (ou texto de concorrência). Um único detector
  (`routing.IsConcurrencyRefusal`, função pura) serve ao roteamento e ao teste
  de chaves — a regra da #33 passa a valer também para 429.
- Recusa assim identificada **não conta** para o limiar de 5 erros em 2 min,
  **não dispara** a espera progressiva e **não** é classificada como `auth`: o
  classificador de erro devolve `rate_limit` e a camada do limite é
  `concurrency`. Tentativas recusadas pelo provedor não geram linha em
  `usage_logs` (invariante da #43: uma requisição, um registro — só a resposta
  entregue é registrada); a recusa é visível pela auditoria, pela métrica e
  pelo log estruturado.
- No lugar, **resfriamento curto** da chave (`AIPP_CONCURRENCY_COOLDOWN`,
  5 s; 0 desliga): sessões novas preferem outras chaves até expirar; expirado,
  a chave volta a ser candidata normalmente. Afinidade não olha o resfriamento.
- A entrada em resfriamento é auditada **na borda** (só quando a chave entra;
  repetição dentro do resfriamento não gera nova linha): ação
  `provider_key.cooldown`, metadata `reason: rate_limited`, `trigger:
  concurrency_limit`, `status_code`, `provider_slug`, `limit_layer:
  concurrency` e a mensagem upstream sanitizada.
- Com a fila de espera desligada (`AIPP_KEY_WAIT_ENABLED=false`), a requisição
  recusada segue para a próxima chave como antes; ligada, vale a RF-21.
- Métrica `aipp_key_concurrency_refusals_total{provider}`.

### RF-21 — Vaga por chave e fila de espera, com prioridade para a afinidade
- **Saturação reativa, sem número configurado.** O pool conta, em memória, as
  requisições em curso por chave (`KeySlots`: do envio ao fim do stream) e
  marca como **ocupada** a chave que o provedor recusou por concorrência,
  guardando a recusa original (status e corpo). A vaga abre quando uma
  requisição em curso na chave termina (em-voo abaixo do nível da recusa) ou
  por sondagem a cada `AIPP_CONCURRENCY_COOLDOWN` (cliente externo usando a
  mesma chave); ocupação sem nenhuma em-voo nossa (nível 0) expira por tempo.
- **Afinidade espera e não migra:** requisição com afinidade cuja chave está
  ocupada espera a vaga nela, sem migrar enquanto durar a recusa de
  concorrência (ADR-0020). **Sessão nova** escolhe entre chaves não-ocupadas;
  com todas ocupadas, espera na fila "qualquer chave" do provedor e re-resolve
  quando uma vaga abre.
- **Teto de espera por chave**, campo "espera máxima por vaga" no painel
  (minutos no formulário; coluna `provider_keys.concurrency_wait_cap_ms`, NULL
  = default global `AIPP_KEY_WAIT_CAP`, 5 min). O teto vale **por requisição** —
  soma de todas as suas esperas —, para uma espera sondada nunca aguardar
  indefinidamente; ele permanece ativo com o overall default `0` da RF-02. Se
  `UPSTREAM_OVERALL_TIMEOUT` for positivo, o contexto total do request também
  pode encerrar a espera antes desse teto. A espera acontece **antes do envio**
  ao provedor, sob o contexto do request — o cliente que desistir cancela a
  espera e o pool limpa a fila.
- **Ao estourar o teto** com a chave ainda recusando: o cliente recebe o
  **429 original do provedor** — status e corpo guardados na ocupação (até
  4 KB; os cabeçalhos do provedor não são guardados), repassados pelo mesmo
  caminho das respostas (o SDK retenta) — nunca um erro inventado pelo pool,
  nunca migração.
- Nenhuma chamada de rede ou banco entra na escolha nem na espera; o em-voo
  nunca vaza: `release` em toda saída da tentativa (sucesso, erro, erro do
  cliente, cancelamento, stream encerrado ou interrompido).
- **Visibilidade:** selo **"ocupada"** no cartão da chave com "N em curso · M
  na fila"; métricas `aipp_key_inflight{provider}`, `aipp_key_waiters{provider}`,
  `aipp_key_wait_duration_seconds{provider}` e
  `aipp_key_wait_exhausted_total{provider}`.
- Interruptor `AIPP_KEY_WAIT_ENABLED` (ligado; desligado = só a RF-20).
- Não coberto: a Z.ai, em alguns casos, derruba a conexão em vez de responder —
  sem corpo para classificar, segue o caminho de hoje.

### RF-22 — Admin pode desativar manualmente chave auto-desativada
- O cartão de chave `auto_disabled` oferece **"Desativar"** ao lado de "Forçar
  reativação"; em chave ativa, "Desativar" continua como hoje; em chave
  desativada manualmente, só "Forçar reativação".
- A transição `auto_disabled → manual_disabled` zera a data agendada
  (`disabled_until` NULL), grava motivo `manual`, tira a chave das candidatas
  do LRU (notificação explícita pelo handler) e registra na auditoria
  (`provider_key.manual_disable`) o estado anterior — status, motivo e data
  que valiam.
- O agendador de reativação (30 s) e a reativação lazy **nunca** devolvem uma
  chave `manual_disabled`: a lista só pega `auto_disabled` com data.
- "Forçar reativação" continua disponível e sujeito à guarda da RF-18.

### RF-23 — Script de configuração do cliente a partir de conta existente
- Rota pública `GET /setup/configure-opencode.sh` (admin mux, junto de
  `/invite/{token}` e `/setup/update-models.sh`) serve script bash
  (`curl | bash`) com `set -euo pipefail`, exigindo `jq`; nenhum segredo é
  interpolado no script. Para criar conta **nova**, segue o convite (RF-06);
  este caminho é para quem já tem conta e precisa reconfigurar o cliente.
- O script pede usuário e senha no terminal (leitura via `/dev/tty` — o
  stdin do pipe do `curl` não é o teclado) e faz login em `POST /web/login`
  com cookie jar temporário: até **3 tentativas** (401 → repete; esgotadas →
  aborta), senha nunca ecoada nem logada (`unset` logo após o login, cookie
  jar destruído no fim). O CSRF vem do `csrf_token` da resposta do login e
  viaja como header `X-CSRF-Token` nas mutações.
- Em `GET /api/web/me/tokens`, garante um token ativo para o OpenCode: sem
  `opencode` ativo → cria com esse nome; com `opencode` ativo → pergunta no
  terminal entre **revogar e recriar** (`DELETE /api/web/me/tokens/{id}`) e
  criar sufixo (`opencode-2`, `opencode-3`, …; Enter = sufixo, default
  seguro). O token só conta como existente se **ativo** (revogado não impede
  recriar o nome); o nome novo é sempre calculado da lista fresca de tokens
  ativos que casam `^opencode(-[0-9]+)?$` — sem colisão de sufixos. A
  decisão interativa existe porque o segredo de um token não é recuperável:
  o servidor persiste só o HMAC — o segredo só existe na máquina onde o
  token foi criado.
- Em seguida busca o catálogo com o token novo
  (`GET /api/models?format=opencode` ou `?format=opencode-v2`), com o
  fail-safe do RF-13: rejeita a lista OpenAI/payload vazio e aborta **sem
  alterar** o config. O layout V1/V2 segue a regra do convite (ADR-0018):
  OpenCode major ≥ 2 (via `opencode --version`) **e** payload V2 válido →
  V2; caso contrário V1.
- Faz backup prévio do config quando existente
  (`opencode.json.bak-<timestamp>`), grava o provider `llm-pool` com a
  mesma escrita jq do convite (V1 `provider`/`options`/`npm` e V2
  `providers`/`settings`/`package`, preservando o restante do arquivo) e
  faz logout best-effort (`POST /web/logout`) ao terminar. O `baseURL`
  gravado é `<pool>/api` — mesmo valor que o convite escreve (o script
  deriva `API_URL="${POOL_URL}/api"` e a usa nos endpoints `/api/*` de
  tokens e models); login/logout seguem na raiz (`<pool>/web/*`, sem
  `/api`, como roteia o `composeHandler`).

## 3. Requisitos não-funcionais

### RNF-S — Segurança
- **Envelope encryption AES-256-GCM** das chaves de provedores
  (`nonce(12) || ciphertext || tag`); KEK de 32 bytes via **arquivo readOnly**
  (Secret/ESO), nunca env var nem DB; `encryption_key_id` por chave suporta
  **rotação gradual de KEK** (múltiplas KEKs registradas).
- Tokens: HMAC-SHA256 + pepper externo; convites: SHA-256; senhas: Argon2id.
- **SSRF guard** na `base_url` de provedores (bloqueia loopback, RFC1918,
  link-local, metadata cloud 169.254.x; https obrigatório fora de dev).
- Logs JSON estruturados **sanitizados** (`SanitizingLogger`); segredos decifrados
  zeroizados após uso e jamais logados; hash de afinidade jamais persistido.
- A chave de provedor também é decifrada pela leitura de cota (RF-14): vai só
  no header `Authorization` de uma URL fixa por host (nunca montada a partir de
  entrada), é zeroizada em seguida, removida das mensagens de erro do provedor e
  nunca logada (logs só com `key_id`, host, tipo de erro e duração).
- UI: `html/template` (escape automático), JS via CDN com **SRI**, cookies
  HttpOnly/SameSite, CSRF double-submit, tokens mascarados (`sk-aipp-AB12CD34-•••`).
- DB least-privilege recomendado (role app sem UPDATE/DELETE em `audit_log`);
  DEV_MODE sem KEK usa `IdentityDecryptor` com WARN loud.

### RNF-P — Performance
- 1 réplica, stores in-memory (`LRUStore`, `AffinityStore`, `RateLimiter`,
  `SessionStore`, `MemoryQuotaView`) — decisão consciente (ADR-0001) para 30
  usuários; interfaces prontas para Redis futuro.
- Validação de token: lookup O(1) por `key_id` (índice parcial); dashboard lê só
  rollups; persistência de uso fora do hot path; body limite 10 MB; streaming
  sem buffering de framework. A escolha de chave pela folga (RF-16) consulta só
  a view de cota em memória — nenhuma chamada de rede ou banco no hot path; a
  correção da data de desbloqueio (RF-15) roda fora do request.

### RNF-O — Observabilidade
- Logs JSON com níveis; logs CONTEXT CACHE HIT/MISS; 13 métricas Prometheus no
  código (endpoint gated), entre elas `aipp_quota_reads_total{source,result}`,
  `aipp_quota_poll_disables_total`, `aipp_key_concurrency_refusals_total{provider}`,
  `aipp_key_inflight{provider}`, `aipp_key_waiters{provider}`,
  `aipp_key_wait_duration_seconds{provider}` e
  `aipp_key_wait_exhausted_total{provider}`; preparado para OpenTelemetry (request_id/trace_id);
  stack recomendada Loki + Fluent-bit + Grafana.

### RNF-R — Confiabilidade e retenção
- Graceful shutdown; dead-letter de usage; partição `default` de `usage_logs`
  como alarme de partição faltante; **retenção planejada: DROP de partição de
  `usage_logs` aos 90 dias — NÃO implementada** (ver doc-bugs/pendências);
  rollups por anos, auditoria sem retenção automática.
- Lock otimista (`version`) em config admin; transições de chave via CAS atômico.

### RNF-D — Deploy/compatibilidade
- Helm: app + PostgreSQL embutido (`postgres:16-alpine`, senha auto-gerada
  persistida, PVC com `resource-policy: keep`) ou DB gerenciado via Secret;
  migration Job post-install; NetworkPolicy opcional; distroless nonroot;
  suporte a imagem em registry privado (pull secret).
- Compatibilidade com SDKs OpenAI e coding tools (OpenCode/MiMo) via `/v1` e `/api`.

## 4. Critérios de aceite gerais
1. Cliente OpenAI-compatible troca apenas `baseURL` + `apiKey` e funciona
   (incluindo streaming), sem mudança de código.
2. Com N ≥ 2 chaves habilitadas, a falha de uma é invisível ao cliente
   (failover antes do primeiro chunk) e a chave ruim se auto-desabilita e
   reativa sozinha.
3. Chaves de provedores nunca aparecem em logs, UI ou DB em plaintext; dump do
   DB não compromete chaves nem tokens.
4. Token revogado ou usuário desabilitado perde acesso no request seguinte.
5. Dashboard responde em ms sobre rollups e mostra KPI de `cached_tokens`.
6. Deploy Helm único sobe app + banco + migrations, com zero-downtime em upgrade.
7. `go test -race ./...` e pipeline CI (vet, gofmt, gosec, govulncheck, trivy
   HIGH/CRITICAL, helm lint) verdes.

## 5. Fora de escopo atual (adiado pelo ROADMAP)
- Multi-réplica + Redis (interfaces prontas), HPA/PDB, sticky sessions.
- Ativação do `/metrics` + ServiceMonitor (instrumentação já existe).
- Resolução de **model aliasing** (campo `model_aliases` existe) e modelo "auto".
- Health check periódico de chaves em background (hoje: teste manual na UI; a
  leitura periódica da cota real, RF-17, não é um teste de saúde da chave).
- Provedores de cota além de `api.z.ai` e `api.kimi.com`; "gift reset" da Z.ai
  (escrita na conta do provedor); saldo pay-as-you-go; histórico persistido de
  leituras de cota, alertas e notificações; retirar a estimativa local do plano.
- Times, quotas de tokens por usuário/time, limitação de horário.
- Multi-tenancy real (`organization_id` pavimentado em todas as tabelas).
- Login OAuth (slot reservado no login multi-step).
- Notificação/webhook quando chave é desabilitada.
- **Cálculo de custo** por provedor/modelo e dashboard de custos
  (`model_pricing` e `usage_logs.cost_usd` existem, nullable).
- Failover cross-provider (risco de truncamento por context windows diferentes).
- mTLS interno; **rotação de KEK automatizada** (procedimento manual documentado
  em `internal/adapters/crypto/envelope.go`); Cosign + SLSA (placeholder no CI).
- Expiração de token configurável na UI (campo existe, form não expõe).
