# Deviations of round R12 — Cota real dos planos
<!-- Toda divergência entre o planejado e o implementado. Desvio não declarado
     é o embrião de documentação contraditória. -->

## Deviation 1 — Numeração dos requisitos: RF-10..13 → RF-14..17
- **Planned:** requisitos novos numerados RF-10 a RF-13 no épico #38 e nas
  issues #39–#42 (triagem de 2026-12-11, quando o PRD vivo ia até RF-09).
- **Implemented:** RF-14 a RF-17 (`scope.md`, corpos das issues #38–#42
  atualizados).
- **Reason:** colisão de numeração — o PR #37 entrou na `main` entre a
  triagem e o nascimento da pasta da rodada e trouxe RF-10 a RF-13 (saúde e
  operação, sincronização do catálogo, listagem agregada de modelos, script
  de atualização do cliente). Pela regra de IDs contínuos, a rodada mais
  recente renumera; não é decisão de escopo.
- **Decision registered at:** `scope.md` desta pasta; épico #38.
- **Reference document updated:** `docs/rounds/R12-2026-12-cota-real-planos/scope.md`
  (Requirements introduced); corpos das issues #38, #39, #40, #41, #42; o PRD
  vivo recebe as seções RF-14..17 na implementação desta rodada.

## Deviation 2 — Critério de aceite "make ci-local passa" executado de forma equivalente
- **Planned:** `make ci-local` verde depois de cada merge (design §8.3–§8.4),
  com os binários `govulncheck` e `gosec` instalados na máquina.
- **Implemented:** os portões foram executados de forma equivalente — `go vet`,
  `go test -race`, `gofmt`, `gosec` via `go run` e `govulncheck` via `go run` —
  porque, segundo os relatórios dos implementadores, o binário `govulncheck` da
  máquina foi compilado com Go mais antigo que o toolchain do projeto. O único
  achado é **GO-2026-7051** (`golang.org/x/net v0.62.0`), pré-existente na
  `main` (mesma versão no `go.mod` de `main`) e tratado na #45.
- **Reason:** limitação do ambiente, não do código; a rodada não altera
  dependências. Na reconciliação, `govulncheck ./...` instalado rodou
  normalmente e reproduziu apenas esse achado.
- **Decision registered at:** issues #39–#42 (vereditos por critério de aceite);
  PRs #50, #52, #53 e #54; issue #45 para o achado.
- **Reference document updated:** `docs/reference/architecture.md` §7 (CI —
  os gates continuam os mesmos) e `AGENTS.md` §4 (`make ci-local` antes de
  push) — conferidos, sem mudança necessária; este registro.

## Deviation 3 — Evento de ajuste da data grava `trigger`, não `source`
- **Planned:** design §5.2 — evento de auditoria `quota_adjust` com
  `previous_disabled_until`, `disabled_until` e `source: quota_api`.
- **Implemented:** `routing.QuotaUnlockCorrector` grava `trigger: quota_api`
  (`routing.triggerQuotaAPI`) junto de `reason`, `previous_reason`,
  `previous_disabled_until`, `disabled_until` e `limit_layer`; o poller grava
  `trigger: quota_poll` (`quota.auditTriggerQuotaPoll`) e usa `source` para o
  leitor que respondeu (`zai`/`kimi`).
- **Reason:** `source` já identifica o leitor na fotografia e na métrica
  `aipp_quota_reads_total{source}`; a origem da transição segue o vocabulário
  existente de `audit_log.metadata.trigger` (`auto_disable`).
- **Decision registered at:** `internal/routing/quota_unlock.go`,
  `internal/quota/poller.go`; PR #52 (#40) e PR #54 (#42).
- **Reference document updated:** `docs/reference/prd.md` (RF-15 e RF-17);
  `docs/reference/jornadas.md` (Jornada 2, item 7).

## Deviation 4 — Leitores: classificação e parsing mais defensivos que o desenho (§4.4)
- **Planned:** design §4.4 — Z.ai: recusa de credencial por `code` ∈
  {1001..1004} e por `success == false`; `nextResetTime` como epoch em
  segundos ou milissegundos; Kimi: dois formatos que convivem; mensagens do
  provedor sanitizadas e truncadas (§7).
- **Implemented:**
  - Z.ai: `isZaiAuthCode` também trata `code` 401 e 403 como `auth_failed`;
    `zaiEnvelopeError` marca falha também quando `success` não veio e
    `code ≠ 200` (`success: true` explícito prevalece sobre o código).
  - `parseTimestamp` aceita a renovação como número, texto numérico ou
    RFC3339 (além do epoch em segundos/milissegundos); texto sem fuso vira
    data ausente.
  - Kimi: `usages` em objeto ativa o formato novo; se não render janela (ou
    não vier), `parseKimi` cai para o formato antigo (`usage` + `limits[]`).
  - `Registry` remove a chave da mensagem de erro antes de sanitizar (corpo
    HTTP ≠ 200) e também da `msg` do envelope de falha dentro de um 200 —
    defesa em profundidade adicionada no fix da #39.
- **Reason:** os endpoints não são documentados e o tipo dos campos varia
  entre planos (design §2 e §4.4); as garantias "nunca número inventado" e
  "nunca a chave em mensagem" precisam valer para mais casos do que a amostra
  de referência mostrava.
- **Decision registered at:** `internal/adapters/providerquota/{zai,kimi,parse,registry}.go`;
  PR #50 (#39), commit `6031b8a`.
- **Reference document updated:** `docs/reference/prd.md` (RF-14, hosts,
  classificação de falhas); `docs/reference/architecture.md` §2 e §4.

## Deviation 5 — Poller: relatório, auditoria e guarda mais largos que o desenho (§5.4)
- **Planned:** design §5.4 — `ReadForKey` por chave elegível, transições,
  auditoria (`trigger: quota_poll`), `lru.OnKeyDisabled`; erro por chave não
  derruba a rodada.
- **Implemented:**
  - `PollReport.Failed` também conta a chave cujo provedor não pôde ser
    carregado (sem leitura) e aquela cuja gravação de estado falhou depois da
    leitura; `Skipped` cobre `manual_disabled`, provedor inativo e sem leitor.
  - Metadados de auditoria são um superconjunto do previsto: a desativação
    leva `window_kind`, `source` (leitor) e `read_at`; o ajuste leva
    `previous_reason`, `renewed` e `read_at`, além de
    `previous_disabled_until` e `disabled_until`.
  - Erro de leitura loga em **Debug** no poller (`quota poll: read failed; key
    unchanged`, só `key_id`, host e classe) — o serviço já registrou a falha
    no nível adequado (Warn, ou Error na decifragem).
  - A notificação do LRU é feita pelo valor devolvido por `buildRoutingEngine`
    (a #40 passou a devolver o `lruStore`), não por um LRU construído no poller.
  - Chaves de provedor inativo não são lidas (não estão em serviço).
  - "Agora" só é gravado quando a data atual ainda é futura; com a data já
    vencida, a chave fica com o agendador de reativação (evita gravação e
    evento por rodada sem efeito).
  - `limit_layer` do evento usa o vocabulário de `ClassifyLimitLayer`
    (`window_5h`/`weekly`/`monthly`/`other`), não o `Kind` da janela.
- **Reason:** o desenho fixava o comportamento, não o formato do relatório nem
  dos metadados; o poller foi refinado na própria #42 (commit `55b2e87`) para
  não misturar dialetos de camada no `audit_log` e não gerar gravações
  redundantes.
- **Decision registered at:** `internal/quota/poller.go`; `cmd/aipp/main.go`
  (`routingLRU`); PR #54 (#42).
- **Reference document updated:** `docs/reference/prd.md` (RF-17);
  `docs/reference/architecture.md` §4.

## Deviation 6 — Motor (#41): log de escolha e falha de descriptografia
- **Planned:** design §5.3 — "log de depuração com `key_id` e folga"; "se a
  escolha falhar (candidata vencida, descriptografia), cai no LRU de hoje".
- **Implemented:** a escolha por folga também emite o log Info existente
  `CONTEXT CACHE MISS` com `reason=quota` (o caminho LRU segue com
  `reason=lru`), além do log de depuração com folga, corte e cheias puladas.
  Falha de descriptografia da candidata escolhida **devolve erro**, como nos
  caminhos de afinidade, LRU e fallback — não cai no LRU. O que cai no LRU é
  a ausência de candidata elegível (LRU sem resultado entre as empatadas ou
  store fora do contrato).
- **Reason:** manter o mesmo contrato dos demais caminhos do motor (erro de
  descriptografia é erro de infraestrutura local, não sinal de cota) e não
  criar um terceiro evento de log para a mesma decisão.
- **Decision registered at:** `internal/routing/engine.go` (`ResolveKeyWithAffinity`,
  passo 4, e `pickByHeadroom`); PR #53 (#41).
- **Reference document updated:** `docs/reference/prd.md` (RF-16).

## Deviation 7 — Desbloqueio (#40): porta no painel e assinatura de `buildRoutingEngine`
- **Planned:** design §5.2 — no teste de chaves, "a mesma resolução em segundo
  plano após `ApplyTestStatus`"; montagem no bloco próprio
  `// === Cota real (épico #38) ===` (§5.1).
- **Implemented:** o painel recebe o corretor por uma interface pequena
  consumer-side, `admin.QuotaUnlockScheduler` (`SetQuotaUnlockCorrector`,
  nil-safe), satisfeita pelo mesmo `*routing.QuotaUnlockCorrector` do motor —
  o pacote `admin` não importa `routing` para isso. `buildRoutingEngine` ganhou
  o parâmetro `quotaUnlock` (injetado no `AutoDisableManager`) e passou a
  devolver o `lruStore` em memória, para o wiring do poller (#42).
- **Reason:** regra do projeto — porta mínima no pacote consumidor (ADR-0003);
  e o LRU do engine precisou ser alcançável fora dele sem duplicar instância.
- **Decision registered at:** `internal/adapters/httpserver/admin/key_quota_unlock.go`;
  `cmd/aipp/main.go` (`buildRoutingEngine`); PR #52 (#40).
- **Reference document updated:** `docs/reference/architecture.md` §4 (wiring).

## Deviation 8 — Timeout da leitura: teto fixo do `Registry` desligado do env (encontrado e corrigido na rodada)
- **Planned:** design §4.4/§6 — `NewRegistry(..., WithTimeout)` e
  `AIPP_QUOTA_READ_TIMEOUT` como "tempo máximo de cada leitura".
- **Implemented:** na primeira integração (#39–#42) o wiring não passava
  `WithTimeout`: o `Registry` mantinha o default fixo de 8 s
  (`providerquota.DefaultTimeout`) e o `Service` aplicava
  `AIPP_QUOTA_READ_TIMEOUT` por contexto — o timeout efetivo seria o menor dos
  dois, e valores acima de 8 s não teriam efeito. Encontrado na reconciliação
  documental e **corrigido antes do merge** (commit `7a47458`, PR #50): o
  wiring passa `providerquota.WithTimeout(cfg.QuotaReadTimeout)`, e o mesmo
  limite vale no serviço, no leitor HTTP e na resolução do corretor.
- **Reason:** o desenho previa a opção, mas o `main.go` a omitiu; com o
  default (8s) os dois limites coincidem, por isso os testes não perceberam.
- **Decision registered at:** `cmd/aipp/main.go` (bloco `// === Cota real dos
  planos (épico #38) ===`); `internal/adapters/providerquota/registry.go`
  (`WithTimeout`); commit `7a47458`; PR #50.
- **Reference document updated:** `docs/reference/prd.md` (RF-14);
  `docs/reference/architecture.md` §4 (wiring e tabela de interruptores).

## Deviation 9 — Documentação das variáveis: seção de cota, não as âncoras previstas
- **Planned:** design §5.1/§8.3 — variáveis novas em `README.md` e
  `INSTALL.md`, uma linha por variável, junto às âncoras de cota previstas no
  desenho.
- **Implemented:** as variáveis entraram na seção "Planos e cotas por chave"
  do `README.md` (parágrafos por comportamento) e na seção nova "Cota real
  dos planos (opcional)" do `INSTALL.md` (tabela única com os sete
  interruptores e a orientação de `AIPP_QUOTA_SNAPSHOT_TTL` acima do
  intervalo da leitura periódica).
- **Reason:** as âncoras previstas não existiam nesses arquivos — o
  `INSTALL.md` não tinha seção de cota e o `README.md` só descrevia a
  estimativa local do plano.
- **Decision registered at:** PRs #50, #52, #53 e #54 (commits `79c848f`,
  `080301b`, `a66411e`, `c781bbb`, `9d28dc2`).
- **Reference document updated:** `README.md` ("Planos e cotas por chave");
  `INSTALL.md` ("Cota real dos planos (opcional)").

## Deviation 10 — Respostas reais dos provedores diferem do desenho (§4.4)
- **Planned:** design §4.4 e §9 — formato tratado igual ao da referência
  (openchamber): Kimi com `usages.limit_5h|limit_7d|limit_month_total` OU o
  formato antigo (`usage` + `limits[]`); sem janela legível →
  `malformed_response`; Z.ai com `TOKENS_LIMIT|CREDIT_LIMIT|TIME_LIMIT`; a
  conferência ao vivo como critério de aceite.
- **Implemented:** ambiente de integração, 2026-12-14; fixtures reais com
  números alterados em `kimi_test.go`, `zai_test.go` e `registry_test.go`:
  - Kimi responde HTTP 200 com corpo `{}` para chave de conta **sem plano de
    código**: classificado `provider_error` com mensagem própria ("resposta
    vazia do provedor (conta sem plano de código?)"), não
    `malformed_response` — o formato é reconhecido, o provedor só não tinha
    janela. Um objeto `error` dentro de um 200 é `auth_failed` (vocabulário de
    credencial/permissão) ou `provider_error`, com a mensagem dele.
  - A resposta real da Kimi é **híbrida**: `usages` com `limit_5h` e
    `limit_7d` (sem `limit_month_total` nas contas do pool) vem JUNTO com o
    formato antigo (`usage` + `limits[]`, que repetem as mesmas janelas de
    forma mais grosseira). Quando `usages` rende alguma janela, só ele vira
    janela; o formato antigo é lido apenas quando `usages` não rende nada.
  - Z.ai responde HTTP 200 com `code:500` e "当前用户不存在coding plan"
    para chave **válida** de conta sem plano: `provider_error` (a chave
    autentica), com a mensagem trocada pelo texto nosso "conta sem plano de
    código no provedor". A resposta real de um plano com cota (fixture "plano
    max") trouxe só `CREDIT_LIMIT` (5h e semanal, sem `TIME_LIMIT`),
    `nextResetTime` em milissegundos e `level` como nome do plano.
  - Nos planos do pool, os dois provedores retornaram apenas as janelas
    **5h e semanal** — não há janela mensal (ver Deviation 11).
- **Reason:** os endpoints não são documentados (design §2); o desenho tratou
  o que a referência mostrava e deixou o resto como erro explícito. O teste
  real mostrou que "sem plano" não é defeito de leitura e que o hibridismo é
  a norma, não a alternativa.
- **Decision registered at:** `internal/adapters/providerquota/{kimi,zai}.go`;
  commits `0b32ee6` e `d42e0c1`; PR #50.
- **Atualização posterior (#60):** a classificação "sem plano" virou a classe
  `no_plan` (em vez de `provider_error`), base da regra RF-18 — ver Deviation 18.
- **Reference document updated:** `docs/reference/prd.md` (RF-14 — hosts,
  janelas e classificação de falhas); `docs/reference/architecture.md` §2 e §4;
  `docs/reference/jornadas.md` (Jornada 2, item 5); `README.md` ("Planos e
  cotas por chave").

## Deviation 11 — Critérios de aceite 1 e 2 da #39 falam em janela mensal que o provedor não retorna
- **Planned:** issue #39, critérios 1 e 2 — "mostra as janelas 5h, semanal e
  mensal com % usado e horário de renovação", conferidos ao vivo contra o
  painel de cada provedor.
- **Implemented:** o provedor não retorna janela mensal para as contas do
  pool (Z.ai: dois `CREDIT_LIMIT`, 5h e semanal; Kimi: `limit_5h` e
  `limit_7d`, sem `limit_month_total`). O cartão mostra as janelas que o
  provedor informar — duas em 2026-12-14 — com % usado, renovação e, na Z.ai,
  o nome do plano. O leitor trata `monthly` (Kimi `limit_month_total`; Z.ai
  `TIME_LIMIT`, rótulo "MCP Tools") caso o provedor a informe.
- **Reason:** o critério foi escrito a partir do formato de referência do
  openchamber, antes de qualquer amostra ao vivo (design §2). O produto
  entrega o que o provedor expõe; inventar uma janela mensal violaria a regra
  "nunca número inventado".
- **Decision registered at:** este registro; issue #39 (critérios 1 e 2
  atendidos em parte — 5h e semanal conferíveis; mensal inexistente). **A
  conferência ao vivo pelo humano fica pendente** no aceite da #39 e do épico
  #38.
- **Reference document updated:** `docs/reference/prd.md` (RF-14 — "as
  janelas que o provedor informar (nos planos do pool, em 2026-12-14: 5h e
  semanal)"); `docs/reference/jornadas.md` (Jornada 2, item 5); `README.md`
  ("Planos e cotas por chave").

## Deviation 12 — Painel: erro do provedor mostra o motivo informado por ele
- **Planned:** design §5.1 — erros como texto claro, um por classe
  ("provedor indisponível" para erro do provedor); `QuotaError.Msg` descrita
  como "já sanitizada e curta" para o erro formatado em logs (§4.1).
- **Implemented:** no `provider_error`, o cartão mostra "erro do provedor:
  <mensagem>" — a mensagem do provedor já sanitizada pelo leitor/`Registry`
  e sem a chave, truncada em 80 runas (`admin.providerErrorMsgMax`); ex.:
  "erro do provedor: conta sem plano de código no provedor" (Z.ai) ou "erro
  do provedor: resposta vazia do provedor (conta sem plano de código?)"
  (Kimi). Sem mensagem, "provedor indisponível". Os demais erros seguem com
  o texto fixo, e `Msg` nunca vai para a tela neles. As mensagens próprias
  dos leitores e do `Registry` passaram a PT-BR.
- **Reason:** no teste real, "provedor indisponível" escondia o caso mais
  comum — chave válida de conta sem plano de código; o admin precisa ler o
  motivo. A segurança já estava garantida antes da tela: redação da chave e
  sanitização no `Registry`.
- **Decision registered at:** `internal/adapters/httpserver/admin/key_quota.go`
  (`providerErrorText`); commits `0accaa2` e `d42e0c1`; PR #50.
- **Atualização posterior (#60):** os casos "sem plano" deixaram de ser
  `provider_error` e viraram a classe própria `no_plan`, com texto próprio
  ("sem plano de código ativo no provedor") — ver Deviation 18. O formato
  "erro do provedor: <motivo>" continua valendo para os demais erros do
  provedor.
- **Reference document updated:** `docs/reference/prd.md` (RF-14 — painel);
  `docs/reference/architecture.md` §4 (fluxo 1); `docs/reference/jornadas.md`
  (Jornada 2, item 5); `README.md` ("Planos e cotas por chave").

## Deviation 13 — Poller: ajuste da data de desbloqueio sem regra de idempotência (encontrado no teste local e corrigido na rodada)
- **Planned:** design §5.4 — "chave auto-desativada por `quota_exceeded` ou
  `parse_failed_retry`: leitura ainda esgotada → `AdjustAutoDisabled(
  quota_exceeded, data)`", sem regra de idempotência: cada rodada relê as
  chaves e decidia só pelo estado da janela.
- **Implemented:** o teste local com dados reais mostrou o poller reescrevendo
  a mesma data e acrescentando o mesmo evento `provider_key.quota_adjust` a
  cada rodada de 5 min — quatro chaves reajustadas e quatro eventos por rodada,
  para sempre. Corrigido no commit `dbd0b15` (PR #54): `adjustmentIsNoop` pula
  o ajuste quando o motivo já é `quota_exceeded` e a data armazenada é a
  própria renovação lida, com tolerância de 1 s (`adjustTolerance` — o banco
  guarda microssegundos, o provedor informa segundos); `parse_failed_retry`
  nunca é no-op (vira `quota_exceeded`). A decisão de não ajustar deixa só log
  de depuração, e a chave conta como lida no relatório da rodada.
- **Reason:** sem a regra, a tarefa periódica virava fonte infindável de
  gravações e eventos para toda chave desativada por cota com a janela ainda
  esgotada — exatamente o estado normal entre o estouro e a renovação. A regra
  espelha a do corretor de desbloqueio do routing (`QuotaUnlockCorrector`:
  mesma data e mesmo motivo, nada a corrigir).
- **Decision registered at:** este registro; PR #54 (#42), commit `dbd0b15`;
  `internal/quota/poller.go` (`adjustmentIsNoop`).
- **Reference document updated:** `docs/reference/prd.md` (RF-17);
  `docs/reference/architecture.md` §4.

## Deviation 14 — A onda cresceu de quatro para cinco issues (entra #60)
- **Planned:** `scope.md`/`design.md` — quatro issues de implementação
  (#39–#42), fechadas na integração com o teste real.
- **Implemented:** uma quinta filha, a **#60** (polimento do painel + a regra
  "chave sem plano de código ativo permanece inativa", RF-18), com código
  próprio e PR #62.
- **Reason:** feedback do humano no teste local de aceite em 2026-12-14, na
  íntegra: "a leitura da tela está ruim … quando não há plano de coding ativo
  a chave deve permanecer inativa".
- **Decision registered at:** issue #60; épico #38; `scope.md` (RF-18 e a
  tabela de execução, atualizados nesta reconciliação).
- **Reference document updated:** `docs/reference/prd.md` (RF-14 e RF-18);
  `docs/rounds/R12-2026-12-cota-real-planos/scope.md`.

## Deviation 15 — O desenho dizia "não há migration"; o motivo `no_plan` exigiu uma
- **Planned:** design §2 e §3 — "Nenhuma migration: só leitura de colunas
  existentes e um `UPDATE` novo"; ADR-0019 — "nenhum esquema de banco novo".
- **Implemented:** a desativação sem retorno agendado usa um motivo novo,
  `no_plan`, e o CHECK de `provider_keys.disabled_reason` só aceitava os seis
  anteriores. Foi criado o par
  `migrations/202612141400_add_key_disabled_reason_no_plan.{up,down}.sql` (o up
  derruba e recria o CHECK com a lista completa e comentário; o down primeiro
  reclassifica as linhas `no_plan` como `auth_failed` e só então restaura o
  CHECK anterior), com teste de disciplina em `migrations/migrations_test.go` e
  teste de integração em
  `internal/adapters/postgres/migrate_no_plan_integration_test.go`.
- **Reason:** o desenho não previa uma desativação nova; sem ampliar o CHECK,
  a gravação de `no_plan` falharia no banco. O `disabled_until` continua sendo
  coluna existente — só passa a admitir o caso "sem retorno agendado".
- **Decision registered at:** PR #62 (#60); commits `2e7e555` e seguintes.
- **Reference document updated:** `docs/reference/architecture.md` §2
  (`migrations/`, 8 pares) e §5 (`provider_keys`); `docs/reference/prd.md`
  (RF-18).

## Deviation 16 — Cadastro de chave sem plano: registra, mas nasce desativada
- **Planned:** desenho e RFs da rodada não previam guarda no cadastro; a
  alternativa óbvia seria recusar o registro da chave sem plano.
- **Implemented:** `POST /api/web/admin/keys` registra a chave e, com leitura
  forçada `no_plan`, devolve HTTP 201 com `status: auto_disabled`,
  `disabled_reason: no_plan` e a mensagem "Chave cadastrada, mas mantida
  desativada: a conta não tem plano de código ativo no provedor."
  (`guardNewKeyNoPlan`, auditoria `provider_key.auto_disable` com
  `trigger: key_create`). Falha na gravação do estado deixa a chave ativa —
  o poller a alcança em duas rodadas.
- **Reason:** recusar o cadastro impediria registrar antecipadamente uma chave
  cujo plano será contratado — ela entra no pool sozinha quando o plano voltar
  (devolução do poller). A guarda vale para a ativação, não para o registro.
- **Decision registered at:** `internal/adapters/httpserver/admin/providers.go`
  (`guardNewKeyNoPlan`); PR #62 (#60).
- **Reference document updated:** `docs/reference/prd.md` (RF-18);
  `docs/reference/jornadas.md` (Jornada 2, item 2).

## Deviation 17 — `ApplyTestStatus` não tem CAS: o poller recarrega a chave antes de escrever
- **Planned:** design §5.4 — a desativação por cota é CAS no repositório
  (`TransitionToAutoDisabled`), o que resolveria a concorrência entre réplicas
  e com o disable manual.
- **Implemented:** a desativação `no_plan` precisa gravar `disabled_until`
  NULL, e a única chamada existente com esse efeito é `ApplyTestStatus`, que
  **não tem compare-and-set**. `disableNoPlan` recarrega a chave
  (`KeySource.GetByID`) e só escreve se ela ainda estiver `enabled` — o que
  encurta, mas não elimina, a janela de corrida com um disable manual dado
  durante a rodada (a listagem é um retrato). Limitação documentada no próprio
  código (`disableNoPlan`).
- **Reason:** criar uma escrita CAS nova no repositório seria mais uma
  mudança de contrato numa rodada já longa; a janela residual é de
  milissegundos e o pior caso é um motivo `no_plan` sobrescrever um disable
  manual recente — aceitável e explícito.
- **Decision registered at:** `internal/quota/poller.go` (`disableNoPlan`);
  PR #62 (#60).
- **Reference document updated:** `docs/reference/architecture.md` §4 (conta
  sem plano).

## Deviation 18 — `{}` da Kimi tratado como "sem plano" em endpoint não documentado
- **Planned:** design §2 e §9 — o formato tratado é o do openchamber e "sem
  plano" não existia como hipótese; o teste real classificou `{}` como erro do
  provedor (Deviation 10) e o painel mostrava o motivo (Deviation 12).
- **Implemented:** o payload vazio da Kimi (`{}`, ou `usage`/`limits`/`usages`
  todos vazios) e o envelope `code:500` + "…coding plan" da Z.ai viraram a
  classe **`no_plan`** — a única que desativa a chave e barra a sua ativação.
  Como o endpoint não é documentado e "vazio" pode ser um instante do
  provedor, a desativação automática exige **duas leituras consecutivas**
  (`noPlanDisableThreshold = 2`, em memória) e tem interruptor
  (`AIPP_QUOTA_NO_PLAN_DISABLE`); as guardas de ativação usam leitura forçada
  e só barram o caso positivo.
- **Reason:** mitigar o risco de tirar uma chave boa do pool por uma resposta
  vazia transitória, sem abrir mão da regra do humano ("quando não há plano de
  coding ativo a chave deve permanecer inativa"). Qualquer outra classe de
  erro continua sem efeito sobre o estado da chave.
- **Decision registered at:** `internal/adapters/providerquota/{kimi,zai}.go`
  (`domain.QuotaErrNoPlan`); `internal/quota/poller.go`; PR #62 (#60).
- **Reference document updated:** `docs/reference/prd.md` (RF-14 e RF-18);
  `docs/reference/architecture.md` §4; `docs/reference/jornadas.md`.

## Deviation 19 — Nota de processo: modelos dos subagentes de implementação
- **Planned:** implementação por subagentes no modelo default da sessão.
- **Implemented:** os subagentes de implementação precisaram ser movidos para
  outro modelo (`k3.1-pro`) após falhas de transporte do provedor default
  durante a rodada.
- **Reason:** falhas de transporte do provedor default impediam a execução
  das tarefas; a troca foi operacional e não altera escopo, desenho nem
  critérios de aceite.
- **Decision registered at:** épico #38 e issue #60; nota de processo em
  `docs/rounds/R12-2026-12-cota-real-planos/deviations.md` (sem efeito no
  produto).
- **Reference document updated:** `docs/rounds/R12-2026-12-cota-real-planos/deviations.md`
  (esta nota) — nenhum documento de referência descreve o modelo usado na
  implementação.

## Deviation 20 — #60 depois da revisão visual e do teste real: linhas compactas, conversão e legenda
- **Planned:** o polimento da #60 saiu com uma barra de medição por linha de
  janela e a regra `no_plan` só sobre a chave ATIVA; a chave já auto-desativada
  por cota ficava com o retorno agendado; a legenda "Estados" estava fora do
  escopo do polimento.
- **Implemented:**
  - Cada janela virou **uma linha compacta** (rótulo · barra curta, até 12 rem ·
    percentual + selo "esgotada" · detalhe), depois da revisão visual do
    facilitador, que pediu linhas compactas (commit `419fcda`).
  - A chave já auto-desativada por `quota_exceeded` ou `parse_failed_retry`
    cuja conta não tem plano é **convertida** a `no_plan` com `disabled_until`
    NULL na segunda leitura consecutiva (commit `c6c3ea7`). O teste real
    mostrou as chaves Z.ai 4, 5 e 15 sendo acordadas pelo agendador sem plano:
    o agendador olha só a data. A conversão é idempotente (quem já está
    `no_plan` não é tocada, inclusive entre réplicas), a auditoria leva motivo
    e data anteriores, e o interruptor `AIPP_QUOTA_NO_PLAN_DISABLE` desliga a
    conversão também.
  - A legenda "Estados" virou **uma linha única quebrável** (`.c-key-legend`,
    commit `585d5d8`): bug de layout pré-existente, corrigido dentro do
    polimento (não era um RF).
  - `groupThousands` deixou de ser duplicado no view-model da cota e passou a
    usar o helper compartilhado da #44 (commit `ca8bd37`, após o merge da `main`).
- **Reason:** os dois primeiros pontos só apareceram na revisão visual e no
  teste com dados reais — sem a conversão, o agendador desfazia a regra
  "permanece inativa" na data agendada, exatamente o caso das chaves sem plano
  que já tinham passado por `quota_exceeded`.
- **Decision registered at:** issue #60; épico #38; commits `419fcda`,
  `c6c3ea7`, `585d5d8` e `ca8bd37`.
- **Reference document updated:** `docs/reference/prd.md` (RF-14 e RF-18);
  `docs/reference/architecture.md` §2 e §4; `docs/reference/jornadas.md`
  (Jornada 2, item 5).

## Deviation 21 — Ordem de merge invertida: o PR da #60 entrou primeiro e trouxe a pilha inteira
- **Planned:** a ordem publicada nos PRs — #50 (fundação) → #52 (#40) → #53
  (#41) → #54 (#42) → #62 (#60) → #56 (documentação), cada PR com o seu merge
  próprio.
- **Implemented:** o PR #62 foi mergeado primeiro (`12c14a4`), trazendo os
  commits das cinco issues. O GitHub marcou #50 e #54 como mergeados por
  contenção; #52 e #53 ficaram com o estado "fechado" (sem merge próprio), com
  todo o conteúdo na `main`.
- **Reason:** ao "Atualizar branch" de #52 e #53 para renovar o CI, a `main`
  revelou uma colisão de símbolo — `groupThousands` da #44 em `templates.go` ×
  o nosso em `key_quota.go` — presente em TODOS os ramos da pilha. As
  checagens verdes de #50 e #54 eram de uma junção antiga com a `main` e não
  provavam que a `main` ficaria verde. O ramo da #60 era a única árvore com a
  pilha inteira, a `main` integrada e a deduplicação, verificada por inteiro.
  Decisão do facilitador, dentro da autorização do humano ("concluindo faça
  merge de tudo na main", 2026-12-14).
- **Decision registered at:** épico #38; PRs #50, #52, #53, #54 e #62.
- **Reference document updated:** este registro; os PRs #52 e #53 recebem
  comentário de rastreio.
