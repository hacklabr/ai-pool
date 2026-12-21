# Scope of round R22 — Rollups de uso idempotentes

## Variant
minimal — issue única #47 ("Rollups de uso inflados: job re-agrega a cada
minuto com upsert aditivo"), executada em worktree dedicado
(`feat/47-rollups-idempotentes`, base `764423b`), em paralelo com o trabalho de
stubs de partições no mesmo arquivo `usage_repo.go` (disciplina de região).
Dedup: sem issues anteriores tratando a inflação dos rollups; #44 (estatísticas)
e #15/#16 (dashboard) são consumers, não causas.

## Contexto

O `RollupJob` (`internal/usage/rollup_job.go`) agrega a janela
`[hora fechada anterior, agora)` a cada 1 minuto, e `UpsertRollups`
(`internal/adapters/postgres/usage_repo.go`, ~L197-230) aplicava upsert
ADITIVO (`request_count = usage_rollups.request_count + EXCLUDED.request_count`,
etc.). Cada tick re-somava a hora fechada inteira + a hora parcial sobre os
valores já gravados: com tick de 1 minuto, um bucket fechado era re-agregado
dezenas de vezes por hora — dashboard ~27-90× inflado. O comentário do job
(L15-24) afirmava uma "idempotência aditiva" que não existia.

Aprovação do desenho: briefing da issue #47 com desenho de 4 itens
(substituição, guarda de lacuna, rebuild histórico, coerência de comentários).

## Requirements introduced

- **Manutenção — rebuild de rollups:** CLI one-shot `aipp --rebuild-rollups`
  que reconstrói `usage_rollups` a partir de `usage_logs` (transação única com
  TRUNCATE + INSERT…SELECT agregado, janela de 90 dias = retention), loga
  resumo e sai (precedentes: `--migrate-only`, `--bootstrap-admin-username`,
  `--sync-models`).

## Requirements changed

- **RollupJob / usage_rollups:** o upsert passa a ser por SUBSTITUIÇÃO
  (`col = EXCLUDED.col`): re-agregar a mesma janela não soma; o bucket final
  reflete exatamente os `usage_logs` da janela. A janela do tick ganha guarda
  de lacuna via watermark (`max(bucket_hour)` anterior à última hora fechada):
  começa na primeira hora sem rollup, limitada à última hora fechada — absorve
  lag do collector no minuto final e recupera horas perdidas após downtime
  ≥ 1h. Documentação de código (comentários) alinhada ao comportamento real.

## Requirements discontinued

- (nenhum)

## Out of scope for this round

- Queries do dashboard ("Meu uso", painéis admin) — intocadas.
- Schema de `usage_rollups` e migrations (nenhuma migration nova).
- Edição de `docs/reference/architecture.md` e ADR-0013 (mencionam o upsert
  antigo; atualização na reconciliação — ver deviations.md).
- Seção de partições/stubs de `usage_repo.go` (trabalho paralelo).
- Cost tracking, retenção, dead-letter e demais partes do pipeline de uso.

## Métricas de sucesso

1. Rodar o job duas vezes sobre a mesma janela produz totais idênticos entre
   si e iguais à agregação direta dos `usage_logs`.
2. A hora fechada estabiliza no valor final (inclusive após a virada da hora)
   e a hora parcial acompanha os logs sem re-soma.
3. Após downtime ≥ 1h, o primeiro tick recupera as horas faltantes sem
   duplicar; lag de collector no fim da hora fechada é absorvido.
4. `--rebuild-rollups` corrige rollups inflados para os valores exatos dos
   logs; rodá-lo de novo é sem efeito.
5. Nenhum comentário na região de rollups afirma idempotência aditiva.

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #47 | Substituição no upsert + guarda de lacuna + CLI rebuild + testes de integração + docs da rodada | branch `feat/47-rollups-idempotentes`; worktree `.worktrees/issue-47` |

Cobertura requisito × issue: tudo em #47. Sem tarefas filhas. Reconciliação
conduzida pelo facilitador; PR único para a `main`.

## Critérios de aceite (observáveis, verificáveis por terceiro)

1. **AC1 — Idempotência 2×:** `RunOnce` executado duas vezes com clock
   congelado contra repo real produz totais de `usage_rollups` idênticos entre
   rodadas e iguais à agregação direta dos logs — verificado por teste de
   integração (`TestRollupJob_Integration_IdempotenteDuasRodadas`,
   `TestUsageLogRepo_UpsertRollups_Substitution`).
2. **AC2 — Hora fechada estabiliza / parcial fiel:** com o clock avançando, a
   hora fechada fixa o valor final e a parcial reflete os logs sem re-soma
   (`TestRollupJob_Integration_HoraFechadaEstabiliza`).
3. **AC3 — Downtime ≥ 1h:** rollups sem a última hora fechada são completados
   pelo próximo tick, sem duplicação
   (`TestRollupJob_Integration_RecuperaHoraFaltante`).
4. **AC4 — Rebuild histórico:** `RebuildRollups` + CLI implementados e
   verificados por teste contra agregação SQL direta
   (`TestUsageLogRepo_RebuildRollups`); evidência de execução no ambiente com
   dump de produção pendente (comando exato registrado em deviations.md; a
   evidência será coletada na verificação).
5. **AC5 — Coerência de comentários:** zero comentário afirmando idempotência
   aditiva na região de rollups (grep por "soma"/"incremental"); referências
   remanescentes em docs/migrations listadas em deviations.md.
