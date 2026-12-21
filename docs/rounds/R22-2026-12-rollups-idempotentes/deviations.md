# Deviations — R22 (rollups idempotentes, issue #47)

Registro de desvios em relação ao desenho aprovado. Nenhum desvio silencioso.
Formato por entrada: Planejado → Implementado → Motivo, com decisão e data.

---

## D1 — Referências ao upsert antigo fora do código não editadas

- **Planejado:** reescrever todo comentário que afirme soma incremental, com
  exceção declarada de `docs/reference/architecture.md` (edição proibida na
  rodada).
- **Implementado:** comentários de código reescritos (`internal/usage/rollup_job.go`,
  `internal/adapters/postgres/usage_repo.go`, wiring em `cmd/aipp/main.go`);
  ficaram intocados e divergentes `docs/reference/architecture.md` (L342/L355),
  o ADR-0013 e o `COMMENT ON TABLE usage_rollups` da migration
  `migrations/202606252100_init_schema.up.sql` (L349).
- **Motivo:** `architecture.md` vetado pela instrução da rodada; ADRs são
  imutáveis por regra do repo; migrations já aplicadas não se editam (regra
  inviolável do AGENTS.md).
- **Decisão registrada em:** 2026-12-21, por este arquivo durante a execução
  da rodada R22.
- **Documento de referência atualizado:** `docs/rounds/R22-2026-12-rollups-idempotentes/scope.md`
  (seção Out of scope declara a exclusão); ação de reconciliação acordada:
  atualizar os trechos de `docs/reference/architecture.md` e registrar ADR
  novo na reconciliação da R22.

---

## D2 — AC4 pendente de evidência com dump de produção

- **Planejado:** AC4 exige "evidência de execução no ambiente com dump".
- **Implementado:** rebuild implementado + testado (teste de integração e
  execução real do binário em PostgreSQL 16 descartável, com rollups
  inflados corrigidos e idempotência confirmada — log no report da rodada).
  Dump de produção não estava disponível à implementação.
- **Motivo:** o dump não acompagna o worktree/ambiente de desenvolvimento;
  a instrução prevê exatamente este caso: registrar o comando e marcar
  pendente para coleta na verificação.
- **Decisão registrada em:** 2026-12-21, por este arquivo durante a execução
  da rodada R22.
- **Documento de referência atualizado:** comando exato para coleta da
  evidência abaixo; `scope.md` AC4 já declara "pendente de evidência".

```bash
# 1. Snapshot ANTES (estado inflado):
psql "$DATABASE_URL" -c \
  "SELECT bucket_hour, SUM(request_count) FROM usage_rollups
   WHERE bucket_hour >= now() - interval '7 days'
   GROUP BY 1 ORDER BY 1;"

# 2. Rebuild (janela de manutenção — o dashboard vê a tabela vazia até o commit):
aipp --rebuild-rollups
#    Esperado: "OK: usage_rollups rebuilt from <since> (N rollup rows)." e exit 0.

# 3. Comparação DEPOIS — rollup deve casar 1:1 com os logs:
psql "$DATABASE_URL" -c \
  "SELECT r.bucket_hour, r.request_count AS rollup, l.logs
   FROM (SELECT bucket_hour, SUM(request_count) request_count
         FROM usage_rollups WHERE bucket_hour >= now() - interval '7 days'
         GROUP BY 1) r
   JOIN (SELECT date_trunc('hour', created_at) bucket_hour, COUNT(*) logs
         FROM usage_logs WHERE created_at >= now() - interval '7 days'
         GROUP BY 1) l USING (bucket_hour)
   ORDER BY 1;"

# 4. Idempotência: rodar o passo 2 de novo — totais do passo 3 não mudam.
```

**Evidência coletada na verificação (2026-12-21, facilitador)** — dump local de produção
(`ai-pool-postgres`, restaurado em 2026-12-14). ANTES: 262.502 requests nos logs × 44.252.579
nos rollups (~168×), 2.394 horas divergentes, amostra hora 10:00 = 31 logs × 2.501 rollup.
`--rebuild-rollups`: exit 0, 5.382 rows reconstruídas (janela 90d). DEPOIS: 262.501 × 262.501,
0 horas divergentes, amostra 31 × 31. AC4: **aprovado com evidência** — D2 encerrada; a
execução em produção real permanece para janela de manutenção (passos 2–4 acima).

---

## D3 — GROUP BY do rebuild com nomes explícitos

- **Planejado:** desenho especifica `GROUP BY 1,2,3,4,5` no INSERT…SELECT do
  rebuild.
- **Implementado:** `GROUP BY organization_id, user_id, provider_id, model,
  bucket_hour` (nomes explícitos).
- **Motivo:** semântica idêntica; consistência com `AggregateHourFromLogs`,
  que já usa nomes explícitos; nomes sobrevivem a reordenação do SELECT.
- **Decisão registrada em:** 2026-12-21, por este arquivo durante a execução
  da rodada R22.
- **Documento de referência atualizado:** `scope.md` (Requirements changed —
  RollupJob/usage_rollups) descreve o comportamento, não a forma SQL; sem
  ação adicional.

---

## D4 — Correção de comentário pré-existente divergente no wiring

- **Planejado:** apenas reescrever comentários que afirmam soma incremental.
- **Implementado:** além disso, corrigido o comentário do wiring do
  `RollupJob` em `cmd/aipp/main.go`, que dizia "a cada 5min" enquanto o código
  passa `time.Minute`.
- **Motivo:** item 4 do desenho (comentários coerentes); o comentário
  descrevia incorretamente o comportamento do trecho que eu já tocava.
- **Decisão registrada em:** 2026-12-21, por este arquivo durante a execução
  da rodada R22.
- **Documento de referência atualizado:** sem ação adicional (comentário de
  código já coerente; nenhum doc de referência descreve o intervalo).

---

## Não-desvios relevantes (rastreabilidade)

- **RollupJobPort + mock:** `LastRolledUpClosedHour` adicionada à porta
  (previsível do desenho — "novo método de repo"); `mockRollupRepo` em
  `internal/usage/usage_test.go` atualizado. Decisão registrada em 2026-12-21.
- **Disciplina de região:** métodos novos em arquivo novo
  `internal/adapters/postgres/rollup_rebuild.go`; seção de partições/stubs
  (~L1026+) intocada; `UpsertRollups` alterado in-place (necessário, é o bug).
- **Integridade:** nenhuma migration alterada, nenhum schema alterado, nenhuma
  query de dashboard alterada, logger injetado apenas (sem `slog.Default()`).
