# Scope of round R23 — Partição automática e retenção do log de uso

## Variant
minimal — execução direta por especialista de implementação da issue #6
(triagem Engenharia, board Projects #28). Base da branch: `764423b`
(v0.18.1). Decisões vinculadoras pré-registradas em DECISIONS.md: **D10**
(CronJob Kubernetes, não pg_partman, para pré-criação de partições) e **D9**
(retenção de `usage_logs` por DROP de partição aos 90 dias).

## Contexto

`usage_logs` é `PARTITION BY RANGE (created_at)` mensal; a migration inicial
cria partições pré-vendidas só até 2026-09 além da `usage_logs_default`. Em
dezembro de 2026 não há partição do mês corrente nem automação de criação
futura: todo INSERT do coletor cai silenciosamente na DEFAULT, que cresce sem
bound e concentra o custo de varredura. Não há retenção: rows antigas
acumulam indefinidamente (D9 previa DROP aos 90 dias). Os métodos estavam
declarados apenas como stubs em comentário no `usage_repo.go`
(`EnsureFuturePartitions`, `DropOldPartitions`; `ReprocessDeadLetter`
permanece fora de escopo desta rodada).

Público afetado: operadores do pool (custo de consulta e risco de degradação
do painel de estatísticas) e conformidade LGPD da política de retenção.

## Desenho aprovado (implementado à risca)

- `internal/adapters/postgres/partitions_repo.go` (arquivo novo, métodos
  sobre `*UsageLogRepo`):
  - `EnsureFuturePartitions(ctx, monthsAhead)`: para mês corrente (UTC) +
    monthsAhead, checagem idempotente via catálogo (`to_regclass`); se a
    partição `usage_logs_YYYY_MM` não existe, dança da DEFAULT em UMA
    transação por mês: `BEGIN` → `LOCK TABLE usage_logs_default IN ACCESS
    EXCLUSIVE MODE` → move rows do período para tabela de staging → apaga da
    DEFAULT → `CREATE TABLE ... PARTITION OF usage_logs FOR VALUES FROM (...)
    TO (...)` → reinsere do staging (mesmos ids, `OVERRIDING SYSTEM VALUE`)
    → `COMMIT`. Rows de meses fora da lista permanecem na DEFAULT.
  - `DropOldPartitions(ctx, retentionDays)`: enumera partições filhas de
    `usage_logs` via `pg_inherits` (equivalente funcional ao
    `pg_partition_tree` — ver deviations), derrupa as cujo fim do intervalo ≤
    `now() - retentionDays` e NUNCA derrupa `usage_logs_default`; purga
    também `DELETE FROM usage_logs_default WHERE created_at < $1`
    (placeholder).
- CLI one-shot `aipp --partitions-maintain` (precedente `--migrate-only`):
  conecta, roda ensure + drop, loga resumo (criadas/derrupadas/rows movidas/
  purgadas) e sai. Exit 0 sucesso; 1 falha estrutural; 2 config inválida.
- Config 12-factor: `AIPP_PARTITIONS_MONTHS_AHEAD` (default 2, ≥ 0) e
  `AIPP_PARTITIONS_RETENTION_DAYS` (default 90, ≥ 1), padrão de
  `internal/config`.
- CronJob Helm `partitions-cronjob.yaml`: schedule horária `17 * * * *`,
  `concurrencyPolicy: Forbid`, `successfulJobsHistoryLimit: 1`,
  `backoffLimit: 2`, mesma imagem do app com o comando do CLI, `DATABASE_URL`
  do mesmo Secret do deployment, securityContext idêntico (runAsNonRoot,
  readOnlyRootFilesystem, drop ALL, seccomp RuntimeDefault), gateado por
  `partitionsJob.enabled` (default true).

## Requirements introduced

- **(novo comportamento operacional)** Manutenção automática de partições de
  `usage_logs`: pré-criação mensal idempotente com migração sem perda das
  rows caídas na DEFAULT, e retenção por DROP aos 90 dias com purga de órfãs
  da DEFAULT. Disparado por CronJob K8s horário (D10), executado pelo CLI
  one-shot.

## Requirements changed

- (nenhum — comportamento de InsertBatch/rollups do proxy não muda; a
  correção elimina a queda silenciosa na DEFAULT para os meses cobertos)

## Requirements discontinued

- (nenhum)

## Out of scope for this round

- `ReprocessDeadLetter` (reconciliação da dead-letter — stub permanece).
- Região de rollups de `usage_repo.go` (editada em paralelo por outra rodada;
  nenhum código movido da seção).
- pg_partman ou extensões no banco (excluído por D10).
- Migração de rows históricas hoje na DEFAULT para partições retroativas
  além do período do ensure (o ensure só cobre mês corrente + monthsAhead).
- Atualização de `docs/reference/` (architecture.md §5/§7/§8 e PRD §5
  mencionam a dívida; atualização na reconciliação — ver deviations.md).
- Alertas/observabilidade dedicados para rows remanescentes na DEFAULT.

## Métricas de sucesso

1. Duas execuções seguidas do ensure são idempotentes (a segunda não falha
   nem duplica partições).
2. Rows pré-existentes na DEFAULT para o mês corrente migram para a partição
   criada sem perda (contagem antes/depois e ids preservados).
3. A retenção derrupa somente partições cujo intervalo terminou há mais de
   90 dias; a DEFAULT é preservada.
4. `helm lint` e `helm template` (cenários do CI) passam com o CronJob novo.
5. Insert pelo pai com `created_at` do mês corrente pós-ensure cai na
   partição filha certa (verificado por `tableoid`).

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #6 | `partitions_repo.go` + CLI `--partitions-maintain` + config + testes de integração + CronJob Helm + docs da rodada | branch `feat/6-particoes-automaticas` no worktree `issue-6` (isolado da rodada paralela de rollups) |

Cobertura requisito × issue: manutenção de partições (D9+D10) → #6, única.
Sem tasks filhas.

## Critérios de aceite (observáveis, verificáveis por terceiro)

- **AC1** — duas execuções seguidas do ensure são idempotentes: a segunda
  não falha, não cria nada novo (`Created` vazio) e o conjunto de partições
  filhas permanece idêntico.
- **AC2** — com rows pré-existentes na DEFAULT para o mês corrente (insert
  direto do teste), o ensure move as rows para a partição criada sem perda:
  contagem antes/depois igual, ids preservados, e rows de meses fora da
  janela permanecem na DEFAULT.
- **AC3** — com uma partição antiga (fim < now−90d) e uma recente criadas
  por DDL do teste, o drop remove somente a antiga; `usage_logs_default`
  é preservada e órfãs fora da janela de retenção são purgadas.
- **AC4** — o CronJob existe no chart com `helm lint` e `helm template`
  (cenários smoke e prod do CI) passando, gateado por
  `partitionsJob.enabled` (default true).
- **AC5** — insert pelo pai com `created_at` do mês corrente pós-ensure cai
  na partição filha certa (`tableoid` confirma `usage_logs_YYYY_MM` do mês).
