# ADR-0022 — Manutenção de partições do usage_logs por CronJob K8s e CLI one-shot

**Status:** aceito

**Contexto:** o ADR-0013 previa pré-criação de partições "por job periódico" e a retenção por
DROP aos 90 dias (D9/D10 em DECISIONS.md), mas nada existia: as partições param em 2026-09, a
`usage_logs_default` acumula todos os inserts desde então (dump de 2026-12-14: 490.916 rows) e
não havia template no chart Helm (issue #6; dívida crítica no architecture.md §8). Alternativas
consideradas: job in-process no app (em multi-réplica exigiria leader election e acoplaria DDL
ao ciclo do proxy) e `pg_partman` (extensão no banco, fora do padrão do projeto — D10 já havia
recusado).

**Decisão:** vamos implementar a manutenção como CLI one-shot `aipp --partitions-maintain`
(mesmo binário do app; precedente `--migrate-only`) executado por CronJob Kubernetes horário
(`17 * * * *`, `concurrencyPolicy: Forbid`), conforme D10. O CLI executa, em uma rodada:
(1) `EnsureFuturePartitions` — pré-cria as partições do mês corrente + `AIPP_PARTITIONS_MONTHS_AHEAD`
(default 2), movendo em transação única (LOCK ACCESS EXCLUSIVE na `usage_logs_default`) as rows
já caídas na DEFAULT para a partição nova, preservando ids; (2) `DropOldPartitions` — derrupa as
partições cujo fim de intervalo ≤ now − `AIPP_PARTITIONS_RETENTION_DAYS` (default 90, D9) e
purga rows órfãs da DEFAULT fora da janela. A DEFAULT nunca é derrupada; nomes fora da convenção
`usage_logs_YYYY_MM` nunca são dropados sem revisão humana. Este ADR materializa a pendência
registrada no ADR-0013 ("o job de criação de partições ainda não está implementado").

**Consequências:** Positivas: K8s-native, sem extensão no banco, sem estado no app; operação
idempotente e re-executável; partição nova nasce ≤ 1h após a virada do mês; retenção instantânea
via DROP. Negativas: DDL em runtime pelo app (concessão deliberada — o dono do schema é a
aplicação, como nas migrations); INSERT roteado para a DEFAULT durante a dança pode pousar
órfão após o commit (sem perda de dado; rebalance capturado na issue #84).

**Evidências:** `internal/adapters/postgres/partitions_repo.go`; `cmd/aipp/main.go`
(`--partitions-maintain`); `internal/config/config.go` (`AIPP_PARTITIONS_*`);
`deploy/helm/ai-pool/templates/partitions-cronjob.yaml` + `values.yaml` (bloco `partitionsJob`);
testes `TestEnsureFuturePartitions_*`, `TestDropOldPartitions_Retention`,
`TestInsertCurrentMonth_LandsInPartition`; rodada `docs/rounds/R23-2026-12-particoes-usage-logs/`.

**Origem:** issue #6 (rodada R23, 2026-12-21); DECISIONS.md D9/D10.
