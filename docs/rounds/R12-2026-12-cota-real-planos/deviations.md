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

## Deviation 8 — Teto fixo de 8 s no leitor HTTP, além de `AIPP_QUOTA_READ_TIMEOUT`
- **Planned:** design §4.4/§6 — `NewRegistry(..., WithTimeout)` e
  `AIPP_QUOTA_READ_TIMEOUT` como "tempo máximo de cada leitura".
- **Implemented:** o wiring não passa `WithTimeout`; o `Registry` mantém seu
  default fixo (`providerquota.DefaultTimeout`, 8 s) por chamada e o
  `Service` aplica `AIPP_QUOTA_READ_TIMEOUT` por contexto. O timeout efetivo é
  o menor dos dois — valores acima de 8 s não têm efeito.
- **Reason:** com o default (8s) os dois limites coincidem; ligar a opção à
  config é ajuste pontual de wiring que fica fora desta rodada, a fazer
  apenas se algum provedor precisar de mais tempo.
- **Decision registered at:** `cmd/aipp/main.go` (bloco `// === Cota real dos
  planos (épico #38) ===`); `internal/adapters/providerquota/registry.go`.
- **Reference document updated:** `docs/reference/prd.md` (RF-14);
  `docs/reference/architecture.md` §4 (tabela de interruptores).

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
