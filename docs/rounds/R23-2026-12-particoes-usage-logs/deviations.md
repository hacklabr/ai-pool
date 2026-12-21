# Deviations of round R23 — Partição automática e retenção do log de uso

Desvios declarados em relação ao desenho aprovado — nenhum silencioso.
Todos preservam a semântica aprovada; os de enumeração/comando são ajustes
à realidade técnica do PostgreSQL 16 e da imagem distroless.

## Deviation 1 — Documentação de referência não atualizada nesta rodada
- **Planned:** desenho aprovado não pedia edição de `docs/reference/`; a
  delegação mandou registrar aqui que `docs/reference/architecture.md`
  §5/§7/§8 e `docs/reference/prd.md` §5 mencionam a dívida de
  particionamento/retenção.
- **Implemented:** nenhum arquivo de `docs/reference/` tocado; a dívida
  documental continua registrada nesses pontos e passa a ter implementação
  real (`partitions_repo.go`, CLI `--partitions-maintain`, CronJob).
- **Reason:** edição de `docs/reference/` está fora do escopo da rodada
  (instrução explícita da delegação — atualização na reconciliação).
- **Decision registered at:** [prompt de delegação da issue #6 (rodada R23, 2026-12-21)](https://github.com/hacklabr/ai-pool/issues/6) e [DECISIONS.md D9/D10](../../../DECISIONS.md).
- **Reference document updated:** pendente para a reconciliação — [architecture.md §5/§7/§8](../../../docs/reference/architecture.md) e [prd.md §5](../../../docs/reference/prd.md) passarão a citar automação ativa + CLI + CronJob em vez de dívida.

## Deviation 2 — Enumeração de partições via `pg_inherits` (desenho dizia "ex. pg_partition_tree")
- **Planned:** enumeração das partições filhas de `usage_logs` via
  `pg_partition_tree` (exemplo do desenho aprovado).
- **Implemented:** `pg_inherits` + `pg_class` (filhas diretas de
  `usage_logs`, que não tem sub-partições).
- **Reason:** descoberta empírica em PostgreSQL 16 real (container
  `postgres:16-alpine`): a coluna final da `pg_partition_tree` chama-se
  `level`, não `depth` como na documentação — consultas com `depth` falham
  (`SQLSTATE 42703`). `pg_inherits` é estável em todas as versões e evita
  depender do nome de coluna variável.
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6) (teste de integração repro do erro, corrigido na mesma sessão).
- **Reference document updated:** [scope.md](scope.md) (seção "Desenho aprovado" — o equivalente funcional fica registrado nesta nota) e [partitions_repo.go (query `qChildren`)](../../../internal/adapters/postgres/partitions_repo.go).

## Deviation 3 — Comando do CronJob: `["/aipp", "--partitions-maintain"]`
- **Planned:** `command: ["aipp", "--partitions-maintain"]` (desenho
  aprovado, item 3).
- **Implemented:** `command: ["/aipp", "--partitions-maintain"]` — caminho
  absoluto.
- **Reason:** o binário vive em `/aipp` (ENTRYPOINT da imagem distroless),
  fora do `PATH` do container; sem o caminho absoluto o pod falha com
  `exec: "aipp": executable file not found`. Mesma imagem, mesmo binário,
  mesmo flag.
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** [partitions-cronjob.yaml (comentário inline)](../../../deploy/helm/ai-pool/templates/partitions-cronjob.yaml) e [deviations.md](deviations.md) (este arquivo).

## Deviation 4 — Imagem do CronJob via helper `ai-pool.image.migration`
- **Planned:** "mesma imagem do app" (desenho aprovado, item 3).
- **Implemented:** helper `ai-pool.image.migration` (`repository:tag` dos
  values, sempre a imagem NOVA, mesmo com `image.preserveImage=true`).
- **Reason:** o helper do app (`ai-pool.image`) lê a imagem LIVE do
  Deployment quando `preserveImage=true` e poderia fixar uma imagem antiga
  sem a flag `--partitions-maintain`, quebrando o CronJob; o helper do
  migration Job garante o binário da versão alvo (mesmo repositório/tag do
  values — mesma imagem do app em substância).
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** [partitions-cronjob.yaml (comentário de cabeçalho)](../../../deploy/helm/ai-pool/templates/partitions-cronjob.yaml) e [deviations.md](deviations.md) (este arquivo).

## Deviation 5 — Detalhes da dança da DEFAULT (staging e `OVERRIDING SYSTEM VALUE`)
- **Planned:** dança aprovada em linhas gerais: BEGIN → LOCK ACCESS
  EXCLUSIVE na DEFAULT → staging → apaga → CREATE PARTITION → reinsere →
  COMMIT, sem especificar DDL da staging nem tratamento da coluna identity.
- **Implemented:** staging `CREATE TABLE ... (LIKE usage_logs INCLUDING
  DEFAULTS)` criada e derrubada dentro da transação (nome fixo seguro sob
  `concurrencyPolicy: Forbid` + LOCK EXCLUSIVE); reinserção com `INSERT INTO
  usage_logs OVERRIDING SYSTEM VALUE` preservando ids; guarda de consistência
  de contagens (moved = deleted = reinserted) com rollback caso contrário.
- **Reason:** a coluna `id` é `GENERATED ALWAYS AS IDENTITY` — sem a cláusula
  a reinserção falha (`428C9`); preservar ids é a semântica "sem perda"
  exigida pelo AC2 (verificada pelo teste).
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** [scope.md ("Desenho aprovado", item 1)](scope.md) e [partitions_repo.go (`createPartitionFromDefault`)](../../../internal/adapters/postgres/partitions_repo.go).

## Deviation 6 — Comportamento de identidade/constraint herdado pelas partições-filha (afeta testes)
- **Planned:** testes do desenho inseriam direto na DEFAULT/partições sem
  id explícito e com meses quaisquer.
- **Implemented:** descobertas do PostgreSQL 16 respeitadas nos testes:
  partições-filha NÃO herdam IDENTITY (insert direto exige id — helper usa
  ids 9001+); a DEFAULT tem partition constraint (só aceita meses SEM
  partição — meses de teste escolhidos descobertos por construção).
- **Reason:** são invariantes do banco, não do código; os testes precisam
  exercitar o comportamento real de produção.
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6)
  (runs de integração com falha → correção → verde, documentadas em
  [partitions_repo_test.go](../../../internal/adapters/postgres/partitions_repo_test.go)
  nos comentários dos helpers).
- **Reference document updated:** [partitions_repo_test.go (comentários dos helpers `insertMinimalUsageLog`/`insertMinimalUsageLogViaParent`)](../../../internal/adapters/postgres/partitions_repo_test.go) e [deviations.md](deviations.md) (este arquivo).

## Deviation 7 — Retenção com floor de 1 dia e monthsAhead ≥ 0 na config
- **Planned:** desenho dava os defaults (90/2) sem explicitar o floor.
- **Implemented:** `config.Validate` exige `AIPP_PARTITIONS_RETENTION_DAYS
  >= 1` e `AIPP_PARTITIONS_MONTHS_AHEAD >= 0`; `DropOldPartitions` revalida
  defensivamente (erro, não no-op silencioso).
- **Reason:** retenção < 1 dia derrubaria a partição do mês fechado
  imediatamente após a virada — destruição antecipada de dados; validação na
  config segue a precedência `KeyWaitCap` do projeto (zero value inválido).
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** [config.go (comentários dos campos e da validação)](../../../internal/config/config.go), [config_test.go (`TestValidate_PartitionsParams`)](../../../internal/config/config_test.go) e [values.yaml (bloco `partitionsJob`)](../../../deploy/helm/ai-pool/values.yaml).

## Deviation 8 — Falhas pré-existentes na suíte de integração vizinha (não são desta rodada)
- **Planned:** gates da delegação: `go test -race ./...` e integração do
  pacote postgres quando o DB de teste estivesse disponível.
- **Implemented:** todos os gates passam; na suíte de integração COMPLETA do
  pacote, 4 testes vizinhos falham TAMBÉM na base limpa `764423b`
  (verificado por stash → run → stash pop):
  `TestInvitationRepo_Accept`/`_Expired` (FK `invitation_tokens_created_by_fkey`
  sem seed do usuário criador) e `TestRunMigrations_AppliesSchema`/
  `TestMigration_NoPlan_DisabledReason` (versão de schema esperada defasada:
  teste espera `202608141000`, schema atual `202612151942`).
- **Reason:** dívida pré-existente, fora do escopo da #6 — declarada para
  não sujar o veredicto desta rodada nem atribuir a quebra a ela.
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** nenhum nesta rodada — sugerido abrir issue(s) de reconciliação ([base de testes de integração](../../../internal/adapters/postgres/integration_helpers_test.go)) para os dois grupos de falha.

## Deviation 9 — Extras do CronJob e testes de config (fora do desenho mínimo)
- **Planned:** desenho listava schedule/Forbid/history/backoff/imagem/env do
  Secret/securityContext/gate — sem restartPolicy, ttl, failed history nem
  tuning de recursos.
- **Implemented:** `restartPolicy: Never`, `ttlSecondsAfterFinished: 86400`,
  `failedJobsHistoryLimit: 3`, `resources` e placement
  (nodeSelector/tolerations/affinity com fallback global, padrão do
  migration Job) no CronJob; envs `AIPP_PARTITIONS_*` expostas em
  `values.yaml` (`partitionsJob.monthsAhead`/`retentionDays`); testes
  unitários de config para defaults/overrides/validação.
- **Reason:** diagnóstico de pods falhos em CronJob (pod falho persiste para
  inspeção), auditoria de logs consistente com o migration Job, e tuning dos
  parâmetros 12-factor sem rebuild — o desenho pedia parâmetros via config
  12-factor e o values é o veículo natural no chart.
- **Decision registered at:** [sessão de execução da rodada R23, 2026-12-21](https://github.com/hacklabr/ai-pool/issues/6).
- **Reference document updated:** [scope.md ("Desenho aprovado", item 4)](scope.md) e [values.yaml (bloco `partitionsJob`)](../../../deploy/helm/ai-pool/values.yaml).
