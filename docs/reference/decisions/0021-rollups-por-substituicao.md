# ADR-0021 — Rollups por substituição com guarda de lacuna e rebuild one-shot

**Status:** aceito

**Contexto:** o ADR-0013 definiu os rollups como "upsert idempotente (ON CONFLICT DO UPDATE)".
Na prática o formato implementado era ADITIVO (`col = usage_rollups.col + EXCLUDED.col`) e o
`RollupJob` re-agregava a janela `[hora fechada, agora)` a cada minuto: cada tick re-somava a
hora fechada inteira + a parcial, inflando o dashboard ~80–168× (dump de produção de 2026-12-14:
262.502 requests nos logs × 44.252.579 nos rollups; 2.394 horas divergentes; issue #47).
Alternativas consideradas: agregar somente a hora fechada (perde o frescor do "meu uso",
requisito do spec §3.4.2) e manter o aditivo com incrementais por tick (frágil — depende de
deduplicar ticks e do collector não atrasar).

**Decisão:** vamos persistir rollups por SUBSTITUIÇÃO (`ON CONFLICT DO UPDATE SET
col = EXCLUDED.col`). Cada tick do `RollupJob` agrega a janela `[primeira hora não consolidada,
agora)` — guarda de lacuna via watermark (`max(bucket_hour)` de horas FECHADAS em
`usage_rollups`, nova query `LastRolledUpClosedHour`; se vazio, começa na última hora fechada) —
e substitui os buckets afetados. Com isso: a hora fechada é reescrita com o total final
(absorvendo lag do collector no minuto final da hora), a hora corrente reflete os logs parciais
e re-executar a mesma janela é idempotente por construção. Downtime ≥ 1 hora fechada é
recuperado no primeiro tick seguinte, sem duplicar. Reconstrução histórica one-shot:
CLI `aipp --rebuild-rollups` (TRUNCATE + única `INSERT…SELECT` agregada sobre `usage_logs` na
janela de retenção de 90 dias), para corrigir rollups já inflados ou pós-restore de backup.
Este ADR substitui o trecho de SEMÂNTICA de rollups do ADR-0013; o restante do ADR-0013
(particionamento mensal, PK composta, FKs lógicas) permanece válido.

**Consequências:** Positivas: rollups sempre iguais à agregação direta dos logs (verificado 1:1
pós-rebuild no dump); totais do dashboard não dependem de quantos ticks reescreveram o bucket;
o job tolera restart/downtime sem estado externo. Negativas: após downtime longo, o primeiro
tick agrega janela maior (limitado pela guarda — nunca retro-agrega antes do watermark);
rebuild exige janela de manutenção (o TRUNCATE fica visível às leituras até o commit).

**Evidências:** `internal/usage/rollup_job.go` (guarda de lacuna e porto
`LastRolledUpClosedHour`); `internal/adapters/postgres/usage_repo.go` (`UpsertRollups` por
substituição); `internal/adapters/postgres/rollup_rebuild.go` (watermark + rebuild);
`cmd/aipp/main.go` (`--rebuild-rollups`); testes `TestRollupJob_Integration_*` e
`TestUsageLogRepo_{UpsertRollups_Substitution,LastRolledUpClosedHour,RebuildRollups}`;
rodada `docs/rounds/R22-2026-12-rollups-idempotentes/`.

**Origem:** issue #47 (rodada R22, 2026-12-21).
