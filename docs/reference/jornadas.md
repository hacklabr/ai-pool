# Jornadas dos usuários — AI Provider Pool (documento vivo)

> Criado em: 2026-08-13 · Última revisão: 2026-12-17 (jornada 1c — reconfiguração do cliente com conta existente, RF-23; requisições simultâneas RF-20 a RF-22 e cota mensal da assinatura Kimi em revisões anteriores)
> Regra: doc desatualizado é corrigido ou marcado como obsoleto — nunca deixado apodrecendo em silêncio.
> Documento vivo: descreve as jornadas **como existem hoje** no produto.
> Atores: **Consumidor da API** (role `user`), **Administrador** (role `admin`),
> **Operador de plataforma** (deploy/infra).

## Jornada 1 — Consumidor da API

**Objetivo:** sair de zero até consumir LLMs pelo pool em minutos, sem nunca ver
uma chave de provedor.

### 1a. Onboarding via convite (caminho principal)
1. Recebe do admin um comando pessoal e de uso único:
   `curl -fsSL https://ia.hacklab.com.br/invite/inv-XXXXXXXX-... | bash`.
2. O script (idêntico para qualquer token — não revela validade):
   - pede senha (mín. 12 caracteres) e confirmação;
   - pergunta se quer configurar **OpenCode** e/ou **MiMo-Code** automaticamente.
3. O script chama `POST /api/web/invite/{token}/accept` (rate-limitado por IP).
   O servidor, em transação: valida o convite (hash SHA-256, pending, não
   expirado — 24 h), cria o usuário (Argon2id) e gera um token `sk-aipp-...`
   (nome "opencode"), retornando o catálogo de modelos ativos.
4. Se aceito, o script grava o provider `llm-pool` em
   `~/.config/opencode/opencode.json` e/ou `~/.config/mimocode/mimocode.json`
   (`baseURL: <pool>/api`, `apiKey: sk-aipp-...`). No OpenCode V2 (major
   detectado via `opencode --version`), grava o layout nativo
   `providers`/`settings`/`package` com modelos no schema V2
   (`capabilities`, `variants` array — ADR-0018) e remove a entrada V1
   legada; no V1/MiMo-Code, grava `provider`/`options` com modelos
   `modalities` e `limit` context/output.
5. O token é exibido **uma única vez** (prefixo mascarado) — o usuário o guarda.
6. Abre o OpenCode e usa. Pronto.

### 1b. Onboarding manual (alternativa)
1. Faz login em `/web/login` (multi-step; senha criada via convite ou admin).
2. Em **Meus Tokens** (`/web/me/tokens`) cria um token com rótulo; copia o valor
   completo exibido uma única vez.
3. Configura qualquer cliente OpenAI-compatible: `baseURL = <pool>/v1` (ou `/api`),
   `apiKey = sk-aipp-...`.

### 1c. Reconfiguração do cliente com conta existente
1. Máquina nova, sistema reinstalado ou config perdido: roda
   `curl -fsSL https://ia.hacklab.com.br/setup/configure-opencode.sh | bash` —
   sem convite novo. É o caminho preferido para **quem já tem conta**; o
   convite (1a) é só para criar conta, e o manual (1b) segue disponível para
   clientes que não são o OpenCode.
2. O script pede usuário e senha no terminal (nunca ecoados; até 3
   tentativas) e lista os tokens da conta. Sem `opencode` ativo → cria;
   com `opencode` ativo → pergunta entre **revogar e recriar** ou criar um
   adicional (`opencode-2`; Enter = adicional). A pergunta existe porque o
   segredo de um token não é recuperável — só existe na máquina onde o
   token foi criado (o servidor guarda só o HMAC).
3. Grava o provider `llm-pool` no `opencode.json` — layout V1/V2 pela versão
   do OpenCode instalada, catálogo validado com o mesmo fail-safe do script
   de atualização de modelos, backup prévio do arquivo — e encerra a sessão
   no servidor ao terminar. Revogar o `opencode` da máquina antiga invalida
   só o segredo dela; o token novo nasce com escopo igual.

### 1d. Uso contínuo
1. O cliente chama `/v1/chat/completions` com o nome do modelo cadastrado.
2. O pool valida o token (revogação imediata), aplica rate limit
   (**60 req/min**; excesso → 429 + `Retry-After`), resolve a chave:
   - se o cliente envia `X-Session-Id`/`X-Conversation-ID` (o OpenCode envia),
     a mesma conversa volta à mesma chave → **cache de contexto do provedor**
     (economia); o header `X-Context-Cache: HIT|MISS` confirma.
   - sem conversa em andamento (sessão nova), o pool prefere a chave com mais
     folga na leitura da cota real do plano, quando há leitura fresca, e evita
     a que consta com a janela estourada; a menos usada recentemente (LRU)
     desempata e é o plano B. Nada disso atrasa o request (RF-16). Chaves
     **ocupadas** (limite de simultâneas do provedor) também ficam fora dessa
     escolha (RF-21).
3. Se uma chave falha (quota, auth, 5xx), o failover tenta a próxima
   **transparentemente**, antes de qualquer byte chegar ao cliente.
   - **Exceção — limite de requisições simultâneas** (RF-20/RF-21): quando o
     provedor recusa por concorrência (403/429 com "concurrent request limit"
     no Kimi, código 1302 na Z.ai), a chave **não é penalizada** e a conversa
     em andamento **espera a vaga na própria chave** (não migra, preserva o
     cache); sessão nova vai para outra chave não-ocupada e, com todas
     ocupadas, espera na fila. A espera tem teto (5 min por padrão, ajustável
     por chave); ao estourar, o cliente recebe o 429 original do provedor e o
     SDK retenta.
4. Erros legítimos do provedor chegam no formato original — o SDK retenta 429
   sozinho, como faria direto no provedor.
5. O usuário acompanha o próprio consumo em **Meu Uso** (`/web/me/usage`) e pode
   revogar/rotacionar seus tokens a qualquer momento.

**Pontos de dor cobertos:** nunca precisa de chave de provedor; não fica sem
cota se outra chave tem saldo; não configura nada à mão se aceitar o setup.

## Jornada 2 — Administrador

**Objetivo:** operar o pool: capacidade (provedores/chaves/modelos), pessoas e
visibilidade de uso.

1. **Primeiro acesso (bootstrap):**
   - Produção: `kubectl exec deploy/<release> -- /aipp
     --bootstrap-admin-username=admin --bootstrap-admin-password='<≥12 chars>'`
     (idempotente). Dev: variáveis `AIPP_BOOTSTRAP_ADMIN_*` no compose.
   - Login em `/web/login` (protegido: rate limit por IP; timing equalization
     anti-enumeração).
2. **Cadastrar capacidade:**
   - **Provedor**: nome, slug, `base_url` (validada contra SSRF), User-Agent
     global opcional.
   - **Modelo**: nome real no provedor, display name, janela de contexto,
     limite de output, modalidades.
   - **Chave**: rótulo + valor — cifrado imediatamente (AES-256-GCM) e nunca
     mais exibido.
   - **Testar**: botão "testar" (uma chave ou todas) faz chamada real
     `max_tokens=1` e atualiza status (200 reabilita; 401 → `auth_failed`;
     403/429 de concorrência → não altera o status, só reporta, RF-20; 429 de
     cota → `quota_exceeded` com reativação agendada — em provedor com leitor
     de cota, a data é corrigida em segundo plano pela renovação real, RF-15;
     429 de **cota mensal da assinatura** (Kimi) → "cota mensal da assinatura
     esgotada", com retorno na data de renovação do plano quando o admin a
     preencheu — sem ela, 1 h provisório e o aviso "⚠ sem data de renovação
     do plano", #72).
     O 200 **não reativa** quando a leitura da cota diz que a conta não tem
     plano de código ativo: a chave fica desativada, motivo `no_plan`, sem
     data de retorno (RF-18). Cadastrar uma chave assim também é possível,
     mas ela já nasce desativada; e "Forçar reativação" é recusada (409) com
     a mensagem "A conta desta chave não tem plano de código ativo no
     provedor; não é possível reativá-la."
3. **Convidar usuário:** em Usuários → criar convite (só o username) → copiar o
   comando `curl | bash` exibido uma única vez → enviar ao usuário. Acompanha
   status pending/used; revoga convites não usados (expiram em 24 h).
4. **Gerir pessoas e acessos:** listar usuários, ver detalhe, resetar senha,
   desabilitar/reabilitar (efeito imediato no próximo request; não pode
   desabilitar a si mesmo); listar/revogar tokens de qualquer usuário.
5. **Acompanhar saúde do pool:** tela de Chaves mostra estados
   `enabled / auto_disabled / manual_disabled`, motivo em PT-BR (ex.: "cota do
   plano esgotada", "sem plano de código ativo"), contadores de erro e, para
   `auto_disabled`, a data de retorno em destaque no cabeçalho ("↻ volta …",
   "↻ reativação pendente", ou "sem data de reativação agendada"); a legenda
   "Estados" ocupa uma linha única quebrável; pode forçar disable/enable —
   **"Desativar"** aparece tanto em chave ativa quanto em auto-desativada (que
   passa a "desativada manualmente", sem data de retorno, e não volta sozinha;
   RF-22), e "Forçar reativação" nas duas formas de desativada. Chave recusada
   por **cota mensal da assinatura** (Kimi) aparece como "cota mensal da
   assinatura esgotada", com retorno na data de renovação do plano — e, quando
   o campo "renova em" está vazio, com o aviso "⚠ sem data de renovação do
   plano — não é possível calcular o retorno da cota mensal" (preencher a data
   resolve). Chave que o
   provedor recusou por **limite de simultâneas** ganha o selo **"ocupada"**,
   com "N em curso · M na fila" — não é desativada, só espera a vaga (RF-21);
   o modal de edição tem o campo "Espera máxima por vaga" (vazio = padrão de
   5 min). O
   bloco **"cota no provedor"** de cada chave mostra as
   janelas que o provedor informar — nos planos do pool, 5h e semanal — em
   **uma linha compacta por janela**: rótulo, barra curta (até 12 rem) com
   faixa de cor (atenção a partir de 70%, crítica a partir de 95%, "esgotada"
   a partir de 100%), % usado em destaque, quando renova, plano e horário da
   leitura; carregado sob demanda, com botão ↻ por
   chave e **"Atualizar cotas"** para todas (sem testar conexões). Em provedor
   sem leitura ou com falha aparece um texto — no erro do provedor, com o
   motivo informado por ele —, nunca 0% (RF-14). Chaves se auto-desabilitam
   (5 erros/2 min) ou saem do pool antes do primeiro erro quando a leitura
   periódica vê a janela estourada (RF-17); em provedores com leitor, a data
   de desbloqueio é corrigida para a renovação real (RF-15) e reativam
   sozinhas na data certa (scheduler 30 s + lazy). A chave cuja conta não tem
   plano de código ativo **permanece inativa** (RF-18): sai do pool na segunda
   leitura consecutiva, sem data de retorno, e só volta quando o plano volta —
   nem "Forçar reativação", nem o teste, nem o cadastro a colocam de volta. A
   que já estava desativada por cota com retorno agendado é **convertida**
   para `no_plan` na mesma contagem, antes da data, para o agendador não a
   acordar sem plano.
6. **Uso e custos:** Dashboard com KPIs (requests, tokens, **cached_tokens** —
   economia de cache, erros) e gráficos por usuário/provedor/modelo em janela
   de tempo. (Custo em dólar: pavimentado, ainda não calculado — ROADMAP.)
   Para investigação com filtros combinados, a tela **Estatísticas**
   (`/web/admin/usage`) cruza período (presets 24h/7d/30d ou datas, máx. 90d),
   usuário, chave de provedor, provedor e modelo — KPIs, série temporal e
   breakdowns por usuário/chave/modelo. Janela limitada à retenção dos logs
   (90 dias); visões de longo prazo usam o Dashboard (rollups).
7. **Auditoria:** tela append-only com filtros — cobre ações de convites e as
   transições de chave (`provider_key.auto_disable`, `.manual_disable` (com o
   estado anterior quando parte de auto-desativada, RF-22), `.manual_enable`,
   `.reactivate`, `.test_disable`, `.test_enable`, `.quota_adjust`,
   `.cooldown` — entrada em resfriamento por recusa de concorrência, com
   `trigger: concurrency_limit`, RF-20; a leitura da cota real marca a origem com
   `trigger: quota_api | quota_poll | quota_read | key_create`); CRUDs
   ainda não auditam (cobertura parcial é dívida conhecida).

## Jornada 3 — Operador de plataforma (deploy e operação)

1. **Deploy local (teste):** `cp .env.docker.example .env.docker` +
   `docker compose up --build` → UI em `:8088/web/login`, admin seedado;
   migrations rodam automaticamente em DEV_MODE.
2. **Deploy produção (Helm):**
   - Gera **KEK (32 B) + pepper (48 B)** uma única vez, guarda em cofre offline
     ("perdeu = perdeu as chaves cifradas") e materializa o Secret
     `<release>-secrets` (o chart suporta External Secrets Operator, mas a
     produção atual usa Secret manual — ver ADR-0010).
   - Se registry privado: cria pull secret (`ghcr-pull`).
   - `helm install` sobe Deployment (1 réplica, graceful shutdown,
     RollingUpdate zero-downtime) + PostgreSQL StatefulSet embutido (senha
     auto-gerada, PVC preservado com `resource-policy: keep`) — ou aponta para
     DB gerenciado via `postgresql.enabled=false` + Secret com `DATABASE_URL`.
   - **Migration Job** (post-install hook) aguarda o banco e roda
     `aipp --migrate-only` (golang-migrate, embed.FS) — schema nunca sobe no
     startup do app em produção.
   - Smoke test: `/healthz`; bootstrap do admin; cadastro inicial na UI.
3. **Operação contínua:**
   - **Upgrades/rollback:** `helm upgrade` / `helm rollback`; migrations no hook;
     streams de chat não são cortados (graceful shutdown + preStop sleep).
   - **Partições de `usage_logs`:** automatizadas (issue #6, ADR-0022): o CronJob horário
     `<release>-partitions` roda `aipp --partitions-maintain` — pré-cria o mês corrente + 2
     à frente (migrando rows da DEFAULT) e retém 90 dias por DROP. Rows na `usage_logs_default`
     de meses já particionados continuam sendo sinal de alerta — verificação manual:
     `SELECT count(*), min(created_at) FROM usage_logs_default;`
   - **Rotação de senha do PostgreSQL:** `helm upgrade --set
     postgresql.auth.password=...` + restart do pod (Secret regenerado em sync).
   - **Rotação de KEK (anual sugerida, manual):** registrar a KEK nova com novo
     `encryption_key_id`, re-cifrar cada chave (`Decrypt(KEK_antiga)` →
     `Encrypt(KEK_nova)` → UPDATE) — procedimento documentado em
     `internal/adapters/crypto/envelope.go`; decifragem antiga continua
     funcionando durante a transição (múltiplas KEKs coexistem).
   - **Observabilidade:** logs JSON sanitizados → Loki/Grafana (recomendado);
     `/metrics` Prometheus disponível sob feature flag `ENABLE_METRICS=true`;
     dead-letter de usage_logs monitorável (`resolved_at IS NULL`).
   - **Desastre/reset:** `helm uninstall` preserva StatefulSet/PVC do Postgres;
     reset exige deleção explícita. Backup do volume via Velero (opcional);
     DB gerenciado com PITR é o default recomendado.

## Anti-jornadas (o que o sistema impede hoje)
- Consumidor **não consegue** ver chave de provedor nem token de outro usuário
  (anti-IDOR, mascaramento, HMAC).
- Atacante **não consegue** enumerar usuários no login (timing equalization) nem
  validar tokens de convite pelo script (resposta uniforme).
- Admin **não consegue** se trancar fora (não desabilita a si mesmo) nem apontar
  provedor para rede interna/metadata cloud (SSRF guard).
- Um dump do DB **não compromete** chaves (AES-256-GCM + KEK externa) nem tokens
  (HMAC + pepper).
