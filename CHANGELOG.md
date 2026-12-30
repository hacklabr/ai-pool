# Changelog

Todas as mudanças notáveis deste projeto estão documentadas neste arquivo.

O formato segue o [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) e o projeto
adere ao [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.23.0] - 2026-12-30

### Added
- **Popover de renovação nos percentuais de cota** (#90): hover, foco por teclado
  e toque mostram a janela, data/hora absoluta e tempo relativo até a renovação.
  O tooltip é associado por `aria-describedby`, atualizado junto com a célula nas
  respostas OOB e não aparece quando o provedor não informa a data. Cotas
  esgotadas mantêm a renovação visível abaixo de 100%
- Chart **0.9.0**

## [0.22.2] - 2026-12-23

### Fixed
- **Percentuais zerados incorretamente pela API da Kimi** (#90): quando uma
  janela nova de 5h/semanal informa zero, o contador legado da mesma janela é
  positivo e os resets coincidem (tolerância de serialização de 2s), o painel usa
  o contador legado. Resets divergentes não são misturados; plano novo sem
  `limit_7d` não ganha semanal a partir de placeholder legado zerado. Zero real
  continua sendo exibido quando a janela é válida

## [0.22.1] - 2026-12-23

### Fixed
- **Cota semanal da Kimi ausente em respostas híbridas** (#90): o leitor mescla
  os formatos novo e antigo por tipo de janela; 5h/mensal novos não impedem mais
  que a semanal do bloco legado `usage` seja apresentada. O formato novo prevalece
  em duplicatas e respostas totalmente novas/antigas preservam seu comportamento

## [0.22.0] - 2026-12-23

### Changed
- **Cotas do painel de chaves organizadas por janela** (#90): colunas próprias
  para 5h, semanal e mensal mostram somente o percentual utilizado, com verde
  abaixo de 70%, amarelo de 70% a 84,9%, laranja de 85% a 94,9% e vermelho a
  partir de 95%. Em cotas esgotadas, a data de renovação aparece abaixo de 100%.
  A janela MCP Tools deixa de ser exibida. "Ler cota novamente" e os resets
  bancados da Z.ai migram para o menu "Ações"; refresh e gift atualizam as três
  colunas, o retorno e o menu por OOB, sem recarregar a página
- Chart **0.8.0**

## [0.21.0] - 2026-12-22

### Changed
- **Tela de chaves de provedores redesenhada** (#90): cartões substituídos por
  tabela compacta com identidade, estado, uso e cotas alinhados; operações
  reunidas em dropdown "Ações" acessível, preservando HTMX, CSRF e confirmações.
  Chaves desativadas manualmente ou sem plano ativo ficam recolhidas por padrão,
  com "Mostrar indisponíveis (N)" e contagem sincronizada após atualizações OOB;
  demais chaves auto-desativadas continuam visíveis. Layout móvel, tema escuro e
  cabeçalhos acessíveis revisados. Nenhum endpoint ou regra de negócio alterado
- Chart **0.7.0**

## [0.20.0] - 2026-12-22

### Added
- **Botão "antecipar renovação" (gift reset da Z.ai) no painel de chaves** (#88):
  quando a leitura de uso é da Z.ai e há reset bancado disponível para a janela
  5h ou semanal (endpoint `customer-package-reset/list` do provedor), o bloco
  "cota no provedor" mostra um botão por janela que consome o gift
  (`customer-package-reset/use`) e zera a janela na hora, antecipando a
  renovação natural. A escolha do registro é do servidor (o mais próximo de
  expirar; a UI nunca manda `recordId`); botão desabilitado com a janela fresca
  (folga ≥ 95% — o gift é não-renovável), urgência quando expira em <1h e
  expiração no tooltip. Após o consumo a cota é relida e a chave
  `auto_disabled` por `quota_exceeded` é reativada pela guarda da reativação
  manual (`no_plan` recusa) quando não sobrou janela esgotada; consumo
  auditado (`provider_key.gift_reset_use`). Kimi não tem reset bancado
  (verificado no openchamber): sem botão e sem consulta
- Chart **0.6.0**

## [0.19.1] - 2026-12-22

### Fixed
- **`configure-opencode.sh` gravava `baseURL` sem `/api`** (#87): provider do
  OpenCode ficava inacessível (404 em `/chat/completions` na raiz). O script
  agora grava `baseURL = <pool>/api` — mesmo valor do convite (regressão
  introduzida na v0.18.0, #79). **Quem rodou o script da v0.18.0 corrige
  re-executando-o uma vez** (`curl -fsSL <pool>/setup/configure-opencode.sh | bash`)
  — ele sobrescreve o provider inteiro; até lá, o `update-models.sh` também
  falha sobre o config antigo (lê o `baseURL` dele).

## [0.19.0] - 2026-12-22

### Added
- **Automação de partições do `usage_logs`** (#6): novo comando one-shot
  `aipp --partitions-maintain` pré-cria as partições mensais do mês corrente + 2
  (`AIPP_PARTITIONS_MONTHS_AHEAD`, default 2), migrando para a partição nova as
  rows que já caíram na `usage_logs_default` (transação única com lock exclusivo,
  ids preservados, rollback seguro em qualquer passo), e aplica a retenção de
  90 dias por DROP de partição (`AIPP_PARTITIONS_RETENTION_DAYS`, default 90).
  A DEFAULT nunca é derrubada; nomes fora da convenção `usage_logs_YYYY_MM`
  nunca são dropados sem revisão humana
- Chart **0.5.0**: CronJob horário `<release>-partitions`
  (`17 * * * *`, `concurrencyPolicy: Forbid`) rodando o comando acima com a
  mesma imagem do app (helper `ai-pool.image.migration`), gateado por
  `partitionsJob.enabled` (default `true`) — encerra a dívida operacional
  crítica de gestão de partições (architecture.md §8.1, ADR-0022)
- Comando **`aipp --rebuild-rollups`** (#47): reconstrói `usage_rollups`
  inteiramente a partir de `usage_logs` (TRUNCATE + única `INSERT…SELECT`
  agregada sobre a janela de retenção de 90 dias, em uma transação) — correção
  histórica para rollups inflados ou pós-restore de backup (ADR-0021)

### Fixed
- **Rollups de uso inflados até ~168×** (#47): o `RollupJob` re-agregava a janela
  `[hora fechada, agora)` a cada minuto com upsert ADITIVO
  (`col = col + EXCLUDED.col`) — cada tick re-somava a hora fechada inteira + a
  parcial (dump de produção: 262.502 requests nos logs × 44.252.579 nos rollups;
  amostra horária 31 × 2.501). O upsert agora SUBSTITUI (`col = EXCLUDED.col`) e
  a janela começa na primeira hora não consolidada (guarda de lacuna via
  watermark de horas fechadas): re-agregar nunca soma, a hora corrente continua
  aparecendo no dashboard em tempo real e downtime ≥ 1h se recupera no primeiro
  tick seguinte, sem duplicar. Pós-rebuild verificado 1:1 contra os logs
  (0 horas divergentes)

### Changed
- Referências atualizadas ao novo comportamento: architecture.md (§5, §7, §8),
  PRD (partições saem do fora-de-escopo) e jornadas (procedimento manual →
  CronJob); decisões registradas em **ADR-0021** e **ADR-0022**

## [0.18.1] - 2026-12-21

### Fixed
- Streams OpenAI longos não são mais cortados pelo timeout total default de 10
  minutos: `UPSTREAM_OVERALL_TIMEOUT=0` (novo default, também exposto pelo Helm
  como `app.upstreamOverallTimeout`) desliga o teto absoluto, mantendo os limites
  de primeiro chunk e inatividade. Um teto positivo continua configurável e,
  assim como idle ou erro de leitura após o commit, agora emite envelope de erro
  OpenAI + `[DONE]` no SSE (`stream_overall_timeout`, `stream_idle_timeout` ou
  `stream_interrupted`), sem expor o erro do provedor nem inventar
  `finish_reason=stop` (#81)

## [0.18.0] - 2026-12-17

### Added
- Script **`configure-opencode.sh`** (RF-23): reconfigura o cliente OpenCode a
  partir de uma **conta existente**, sem convite novo
  (`curl -fsSL <pool>/setup/configure-opencode.sh | bash`). Login no terminal
  (até 3 tentativas; senha nunca ecoada), cria o token `opencode` ou pergunta
  entre revogar+recriar e criar sufixo (`opencode-2`; Enter = sufixo) quando
  já existe um ativo — o segredo de token não é recuperável, só nasce na
  máquina onde foi criado —, grava o provider `llm-pool` no `opencode.json`
  nos layouts V1/V2 (ADR-0018) com catálogo validado, backup prévio do config
  e logout ao terminar

## [0.17.0] - 2026-12-16

### Added
- Chart **0.4.0**: `image.preserveImage` (default `false`). Com `true`, o Deployment
  reutiliza a imagem que já está rodando (via `lookup`), então `helm upgrade` —
  inclusive o disparado pelo Rancher ao editar values — **não altera a versão do app**.
  Novo helper `ai-pool.image.migration` mantém o hook sempre na imagem da tag alvo,
  para as migrations novas rodarem antes do bump de imagem
- Chart disponível no **Rancher** (ClusterRepo `ai-pool`, git `main`): os dois ambientes
  de produção aparecem em *Apps → Installed Apps* com values editáveis

### Changed
- **CI de produção deixa de rodar `helm upgrade`**: a cada tag `v*`, o job `deploy-prod`
  aplica as migrations da imagem nova (hook do chart, isolado) e só depois executa
  `kubectl set image` + `rollout status` **nos dois ambientes** (`hacklab-ai-pool` e
  `ninjaverso-ai-pool`). Migration falhou = imagem não muda. `fail-fast: false`, para um
  ambiente não cancelar o outro; `deploy-dev` inalterado
- Values de produção passam a ser editados **no Rancher**; o versionado no git é a base
  reproduzível de instalação, e overrides locais ficam em `values-*.local.yaml`
  (gitignored)

### Fixed
- **Deploy de tag quebrado desde 10/11**: `values-prod.yaml`/`values-dev.yaml` tinham
  saído do tracking (`223d64b`) e eram gitignorados (`f4ca7de`), então toda tag falhava
  com `no such file or directory` no `deploy-prod` (v0.15.0, v0.15.1, v0.16.0). Os três
  values de ambiente voltam a ser versionados — sem segredos (KEK/pepper em Secret do
  cluster, senha do postgres auto-gerada, pullSecrets são nomes)
- `values-dev.yaml` com `image.tag` vazio quebrava o rendering do Deployment
- `values-prod.yaml`: Ingress alinhado ao que roda no cluster (`traefik`,
  `letsencrypt-prod-traefik`, `ai-pool-tls-3`) e `migrations.syncModels=false`
  **temporário** até a KEK do prod ser corrigida (44 bytes/base64 → 32 bytes crus)
- `values-ninjaverso-prod.yaml`: annotations de SSE (`proxy-buffering: off`, timeouts)
  incluídas — existiam no Ingress live e seriam removidas num upgrade

### Known issues (registrados, não resolvidos nesta versão)
- `KeyRepo.TouchLastUsedBatch` falha com `column "id" does not exist` (subquery de
  `unnest` sem alias) — afeta apenas o flush de `last_used_at`, pré-existente
- Prod opera com `IdentityDecryptor` por causa da KEK inválida: as chaves de provedor
  estão em plaintext. Correção planejada (re-cifragem + troca da KEK) no runbook
  `devops-scripts/runbooks/ai-pool-kek-e-upgrade-v0-16-0.md`


## [0.16.0] - 2026-12-15

### Added
- Fila de espera por vaga com prioridade para a afinidade (ADR-0020): o pool conta
  em memória as requisições em curso por chave e marca como **ocupada** a chave que o
  provedor recusou por limite de concorrência; a conversa em andamento espera a vaga
  na própria chave (não migra), a sessão nova escolhe entre chaves não-ocupadas e, com
  todas ocupadas, espera na fila "qualquer chave" do provedor — `AIPP_KEY_WAIT_ENABLED`
  (ligado) e `AIPP_KEY_WAIT_CAP` (5 min), teto também por chave no painel ("Espera
  máxima por vaga", coluna `concurrency_wait_cap_ms`, migration `202612151844`) (#67)
- Selo **ocupada** e "N em curso · M na fila" no cartão da chave no painel admin; métricas
  `aipp_key_inflight`, `aipp_key_waiters`, `aipp_key_wait_duration_seconds` e
  `aipp_key_wait_exhausted_total` (#67)

### Changed
- Recusa de concorrência do provedor espera a vaga em vez de migrar de chave: ao estourar
  o teto com a chave ainda recusando, o cliente recebe o **429/403 original do provedor**
  (status e corpo); com a fila desligada (`AIPP_KEY_WAIT_ENABLED=false`) vale o
  resfriamento curto + failover da #66 (ADR-0020) (#67)
- Chave desativada por **cota mensal da assinatura** (motivo `quota_monthly`, #72) não é
  devolvida antes da hora: a leitura periódica (RF-17) não ajusta a data nem para agora
  nem para uma renovação lida (a API de uso só expõe 5h/7d), e a correção de data pela
  leitura (RF-15) não a agenda — vale a data de renovação do plano, e o agendador a
  reativa nela; a conversão para `no_plan` (RF-18) continua valendo também para ela (#72)
- Cartão da chave avisa **"sem data de renovação do plano — não é possível calcular o
  retorno da cota mensal"** quando a última recusa foi mensal e `plan_renewal_date` está
  vazia (ao lado da data provisória); motivo `quota_monthly` com o rótulo "cota mensal da
  assinatura esgotada" e a data de retorno no cabeçalho (#72)

### Fixed
- Kimi: a recusa 429 **"monthly usage limit for this billing cycle"** (cota mensal do
  plano, que a API de uso não expõe) era tratada às cegas — 1 h no teste de chaves, espera
  progressiva no roteamento, e poller/correção devolvendo a chave a cada ciclo. Agora, com
  a data de renovação do plano cadastrada, o teste de chaves e o auto-disable desativam
  com motivo próprio `quota_monthly` e `disabled_until` = próxima renovação do plano
  (auditoria com `limit_layer: monthly` e `disabled_until_source: plan_renewal`); sem a
  data, o comportamento anterior vale e a chave recebe a dica de que falta a renovação
  (migration `202612151942`) (#72)
- Kimi: os textos reais das janelas **semanal** ("weekly (7-day) usage limit") e **5h**
  ("5-hour usage limit") não casavam com o classificador de camada e viravam `other` —
  passam a ser `weekly`/`window_5h`, com a classe de erro `quota` e a correção de data
  pela leitura (#72)

## [0.15.1] - 2026-12-15

### Added
- Painel de chaves registra o desfecho da última leitura de cota por chave
  (`QuotaOutcomeView`), para a apresentação de retorno da chave (#64)

### Fixed
- Chave sem plano de código ativo: o cartão deixa de exibir data de reativação
  enquanto a última leitura for "sem plano" (#64)

## [0.15.0] - 2026-12-15

### Added
- Painel admin: botão "Desativar" também em chave auto-desativada (ao lado de "Forçar
  reativação"); o disable manual tira a chave do LRU na hora e registra na auditoria o
  estado anterior (status, motivo e data) (#68)
- Resfriamento curto para chave recusada por limite de requisições simultâneas —
  `AIPP_CONCURRENCY_COOLDOWN` (5s; 0 desliga) — e ação de auditoria
  `provider_key.cooldown` na entrada em resfriamento (#66)

### Fixed
- Chave não é mais auto-desativada por recusa de limite de concorrência do
  provedor (Kimi 403/429 "concurrent request limit", Z.ai 429 código 1302/3009):
  a recusa não conta como erro da chave (visível na auditoria
  `provider_key.cooldown` e na métrica `aipp_key_concurrency_refusals_total`),
  o classificador de erro a marca como `rate_limit` e a requisição segue por
  outra chave; no teste de chaves, 403 e 429 de concorrência não alteram o
  status (#66)

## [0.14.0] - 2026-12-14

### Added
- Subsistema de cota real (ADR-0019): leitores de cota da Z.ai e da Kimi, com a cota do
  provedor exibida no cartão de cada chave no painel admin (#38, #39)
- Poller que lê a cota periodicamente e desativa a chave antes de o limite estourar —
  `AIPP_QUOTA_POLL_INTERVAL` (5m) e `AIPP_QUOTA_POLL_CONCURRENCY` (4) (#42)
- Escolha da chave em sessão nova pela folga real do plano — `AIPP_QUOTA_SELECT_ENABLED`
  e `AIPP_QUOTA_SELECT_SKIP_PCT` (#41)
- Correção da data de desbloqueio pela leitura da cota — `AIPP_QUOTA_UNLOCK_ENABLED`;
  também disparada no teste de chaves que responde 429 (#40)
- `AIPP_QUOTA_READ_TIMEOUT` (8s) e `AIPP_QUOTA_SNAPSHOT_TTL` (15m) (#39)
- Motivo de desativação `no_plan` para chave cuja conta não tem plano de código no
  provedor; migration `202612141400` amplia o CHECK de `disabled_reason` (#60)
- Painel admin: bloco de cota com barra de medição e faixas de cor, motivo de
  desativação traduzido, mensagem da API nas falhas, cotas atualizadas após teste em lote (#60)
- Tokens em MTokens nos painéis de uso (#44)
- Colunas de tokens 24h/7d/30d na tabela de usuários, com ordenação por coluna (#59)

### Changed
- Chave sem plano de código ativo no provedor sai do pool automaticamente e o painel
  impede reativá-la — `AIPP_QUOTA_NO_PLAN_DISABLE`, **ligado por padrão** (#60)

### Fixed
- Failover não penaliza a chave por cancelamento do cliente, faz failover em 2xx
  pré-commit e não registra uso de tentativa pré-commit (#43)
- Gráficos de uso: `GROUP BY` com posição inválida no breakdown por modelo, JSON inválido
  no gráfico horário, referência ao `$wire` do Livewire, eixos e rótulos em pt-BR (#44)
- Leitor da Kimi reconhece payload vazio e erro no corpo 200; timeout de leitura chega
  ao Registry; mensagens de erro em PT-BR sem expor a chave (#39)
- Correção da data de desbloqueio pelo poller é idempotente (#42)

### Security
- Go 1.26.12 e `golang.org/x/net` v0.64.0 — GO-2026-7051 e correlatas (#45)

## [0.13.0] - 2026-12-07

### Added
- `update-models.sh` migra a config V1→V2 quando encontra OpenCode V2 instalado
- Helm: placement do PostgreSQL e toggle de `sync-models` (chart 0.3.1)

### Fixed
- Catálogo e scripts de setup suportam o schema do OpenCode V2
- Helm: fallback do hook exige KEK/pepper em produção (chart 0.3.2)
- Docs: KEK exige 32 bytes crus; values de ambiente viram locais

### Security
- Go 1.26.11 (vulnerabilidades da stdlib)
- Zera os HIGH do Trivy (`x/net` 0.62.0 + runtime `static-debian13`)

## [0.12.0] - 2026-09-29

### Added
- Painel de estatísticas de utilização em `/web/admin/usage`, com filtros combinados
  (período, usuário, chave de provedor, provedor, modelo), KPIs, série temporal e
  breakdowns sobre `usage_logs` (janela de 90 dias)
- Migration `202609281000`: índice de modelo+tempo em `usage_logs`

### Fixed
- Hash SRI do ECharts no dashboard

## [0.11.2] - 2026-09-28

### Security
- `golang.org/x/crypto` v0.55.0 — CVE-2026-56854 (#35)

## [0.11.1] - 2026-09-28

### Fixed
- Teste de chaves: sem `temperature` fixa na requisição; 403 concorrente transitório
  não altera o status da chave (#33)

## [0.11.0] - 2026-08-15

### Added
- Variações de reasoning effort nos modelos (ADR-0017)

### Changed
- Especificações de modelos passam a vir do models.dev, substituindo o dicionário interno (ADR-0017)

## [0.10.2] - 2026-08-15

### Fixed
- Lista de modelos sempre válida para o OpenCode (`limit.output`) e rotação de chaves
  no sync em 401 (#29, #30)

## [0.10.1] - 2026-08-15

### Fixed
- `/bin/sh` via symlinks na imagem distroless — `kubectl exec` funcional (#28)

## [0.10.0] - 2026-08-15

### Changed
- Imagem base passa a `distroless debug-nonroot`, com shell para operação (ADR-0016)

## [0.9.1] - 2026-08-15

### Security
- Go 1.26.6 — 8 CVEs HIGH da stdlib (CVE-2026-33818, CVE-2026-39821, CVE-2026-46600,
  CVE-2026-56853, CVE-2026-56858, CVE-2026-56859, CVE-2026-56860, CVE-2026-56862)

## [0.9.0] - 2026-08-15

### Added
- Teste manual de chaves de provedor com diagnose do upstream
- Plano nas chaves e auditoria de transições com erro do upstream (#19)
- Uso do plano por ciclo, calibração empírica e subutilização (#20)
- Sincronização de modelos sob demanda: rota `POST /api/web/admin/models/sync` e botão
  "Sincronizar agora" na página de modelos
- Dicionário embutido de especificações de modelos com lookup por nome e aliases;
  `BackfillSpecs` preenche apenas campos vazios

## [0.8.0] - 2026-08-13

### Added
- Sincronização automática do catálogo de modelos: syncer fail-safe, job periódico e
  subcomando `--sync-models`
- `GET /v1/models` agregado do catálogo local
- Rota pública `GET /setup/update-models.sh`
- `output_limit` nos modelos; convite emite `limit{context,output}` para o OpenCode
- Helm: `sync-models` roda após as migrations no job hook

### Fixed
- `golang.org/x/text` v0.39.0

## [0.7.3] - 2026-07-17

### Fixed
- Timeouts de upstream aumentados para modelos de raciocínio

### Security
- Go 1.26.4 → 1.26.5 — CVE-2026-39822

## [0.7.2] - 2026-07-14

### Fixed
- `last_used_at` do LRU é persistido e reconstruído no boot

## [0.7.1] - 2026-07-07

### Changed
- Defaults do pool do Postgres (60/5) e HTTP read timeout de 60s

## [0.7.0] - 2026-07-07

### Fixed
- FK de `invitation_tokens` (`created_by`/`used_by`) passa a `ON DELETE SET NULL` —
  previne 500 ao deletar usuário

## [0.6.0] - 2026-07-06

### Added
- Flag multimodal e `modalities` nos modelos, repassadas ao installer do OpenCode/MiMo

### Changed
- Modal de convite reescrito com Alpine.js (fetch + botão de copiar)

## [0.5.1] - 2026-07-04

### Fixed
- Crash ao escanear colunas nullable (`used_by`/`created_by`) no convite

## [0.5.0] - 2026-07-04

### Added
- Suporte ao MiMo-Code no script de setup do convite

### Fixed
- Script `curl | bash` lê de `/dev/tty` em vez do stdin

## [0.4.0] - 2026-07-04

### Added
- Convite de usuários por token de uso único (24h) com setup automático do OpenCode

## [0.3.0] - 2026-07-02

### Added
- CRUD completo e desabilitação de provedores, modelos, chaves, usuários e tokens no painel admin

### Fixed
- Imports `rafel/ai-pool` → `hacklabr/ai-pool`

## [0.2.2] - 2026-07-01

- Release de teste de deploy em produção; sem mudanças de código

## [0.2.1] - 2026-07-01

### Fixed
- `values-prod.yaml`/`values-dev.yaml` versionados e removidos do `.gitignore`

## [0.2.0] - 2026-07-01

### Added
- Deploy no workflow do GitHub; versões criadas a cada commit na `main`

### Changed
- Chart do PostgreSQL próprio no lugar do chart Bitnami; URL do repositório

### Fixed
- 4 falhas do CI (gosec, helm template, CVEs de deps); job de migration satisfaz a
  validação de produção; pods isolados por labels de componente; tags de imagem sem o
  prefixo `sha-`; `token_pepper` padronizado na docs

## [0.1.0] - 2026-06-26

### Added
- Primeira versão: proxy compatível com a API OpenAI com load balancing e failover de
  chaves, painel admin, Helm chart com PostgreSQL incluído por padrão (subchart
  opcional), `INSTALL.md` e `README.md`

[Unreleased]: https://github.com/hacklabr/ai-pool/compare/v0.16.0...HEAD
[0.16.0]: https://github.com/hacklabr/ai-pool/compare/v0.15.1...v0.16.0
[0.15.1]: https://github.com/hacklabr/ai-pool/compare/v0.15.0...v0.15.1
[0.15.0]: https://github.com/hacklabr/ai-pool/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/hacklabr/ai-pool/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/hacklabr/ai-pool/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/hacklabr/ai-pool/compare/v0.11.2...v0.12.0
[0.11.2]: https://github.com/hacklabr/ai-pool/compare/v0.11.1...v0.11.2
[0.11.1]: https://github.com/hacklabr/ai-pool/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/hacklabr/ai-pool/compare/v0.10.2...v0.11.0
[0.10.2]: https://github.com/hacklabr/ai-pool/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/hacklabr/ai-pool/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/hacklabr/ai-pool/compare/v0.9.1...v0.10.0
[0.9.1]: https://github.com/hacklabr/ai-pool/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/hacklabr/ai-pool/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/hacklabr/ai-pool/compare/v0.7.3...v0.8.0
[0.7.3]: https://github.com/hacklabr/ai-pool/compare/v0.7.2...v0.7.3
[0.7.2]: https://github.com/hacklabr/ai-pool/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/hacklabr/ai-pool/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/hacklabr/ai-pool/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/hacklabr/ai-pool/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/hacklabr/ai-pool/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/hacklabr/ai-pool/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/hacklabr/ai-pool/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/hacklabr/ai-pool/compare/v0.2.2...v0.3.0
[0.2.2]: https://github.com/hacklabr/ai-pool/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/hacklabr/ai-pool/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/hacklabr/ai-pool/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/hacklabr/ai-pool/tree/v0.1.0
