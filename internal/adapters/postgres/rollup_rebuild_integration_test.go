//go:build integration

package postgres

// Testes de integração dos rollups idempotentes (issue #47): upsert por
// SUBSTITUIÇÃO, watermark LastRolledUpClosedHour e rebuild histórico.
// Requer AIPP_TEST_DB apontando para um PostgreSQL descartável (padrão dos
// testes vizinhos). Fonte de verdade em toda asserção: agregação SQL direta
// de usage_logs.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func tsUTC(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// rollupTotals soma TODOS os usage_rollups (a soma de buckets é o que o
// dashboard exibe nos totais do período).
func rollupTotals(ctx context.Context, t *testing.T, pool *pgxpool.Pool) [7]int64 {
	t.Helper()
	var v [7]int64
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(request_count),0), COALESCE(SUM(prompt_tokens),0),
		       COALESCE(SUM(completion_tokens),0), COALESCE(SUM(cached_tokens),0),
		       COALESCE(SUM(total_tokens),0), COALESCE(SUM(error_count),0),
		       COALESCE(SUM(total_latency_ms),0)
		FROM usage_rollups`).Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6])
	if err != nil {
		t.Fatalf("rollupTotals: %v", err)
	}
	return v
}

// logTotals agrega usage_logs direto na janela [from, to) — mesma fórmula do
// AggregateHourFromLogs, mas sem passar pelo rollup.
func logTotals(ctx context.Context, t *testing.T, pool *pgxpool.Pool, from, to time.Time) [7]int64 {
	t.Helper()
	var v [7]int64
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0),
		       COALESCE(SUM(cached_tokens), 0), COALESCE(SUM(total_tokens), 0),
		       COUNT(*) FILTER (WHERE status_code >= 400), COALESCE(SUM(latency_ms), 0)
		FROM usage_logs
		WHERE created_at >= $1 AND created_at < $2`, from, to).
		Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6])
	if err != nil {
		t.Fatalf("logTotals: %v", err)
	}
	return v
}

func assertTotalsEqual(t *testing.T, label string, got, want [7]int64) {
	t.Helper()
	names := [7]string{"request_count", "prompt_tokens", "completion_tokens",
		"cached_tokens", "total_tokens", "error_count", "total_latency_ms"}
	for i := range names {
		if got[i] != want[i] {
			t.Errorf("%s: %s = %d, want %d", label, names[i], got[i], want[i])
		}
	}
}

// TestUsageLogRepo_UpsertRollups_Substitution (AC1, nível repo): upsertar a
// MESMA agregação duas vezes NÃO soma — os totais de usage_rollups permanecem
// iguais à agregação direta dos usage_logs da janela.
func TestUsageLogRepo_UpsertRollups_Substitution(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := execRaw(ctx, dsn, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("setup drop: %v", err)
	}
	if err := RunMigrations(ctx, dsn, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	defer pool.Close()

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC) // hora fechada
	window := base.Add(90 * time.Minute)                  // "agora": 10:30 (parcial 10:00)

	// Hora fechada 09:00: 7 logs (2 com erro 500). Hora parcial 10:00: 4 logs.
	for i := range 7 {
		status := 200
		if i == 3 || i == 5 {
			status = 500
		}
		if err := insertUsageLogFull(ctx, pool, 1, 1, 1, 1, "glm-5.4",
			100+i, 50+i, 20, status, 250+i, base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("seed hora fechada: %v", err)
		}
	}
	for i := range 4 {
		if err := insertUsageLogFull(ctx, pool, 1, 1, 1, 1, "glm-5.4",
			200+i, 80+i, 30, 200, 300+i, base.Add(time.Hour).Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("seed hora parcial: %v", err)
		}
	}

	repo := NewUsageLogRepo(pool)
	rows, err := repo.AggregateHourFromLogs(ctx, 1, tsUTC(base), tsUTC(window))
	if err != nil {
		t.Fatalf("AggregateHourFromLogs: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (uma por bucket horário)", len(rows))
	}

	want := logTotals(ctx, t, pool, base, window.Add(time.Minute))

	if err := repo.UpsertRollups(ctx, rows); err != nil {
		t.Fatalf("UpsertRollups #1: %v", err)
	}
	got1 := rollupTotals(ctx, t, pool)
	assertTotalsEqual(t, "após 1º upsert", got1, want)

	if err := repo.UpsertRollups(ctx, rows); err != nil {
		t.Fatalf("UpsertRollups #2: %v", err)
	}
	got2 := rollupTotals(ctx, t, pool)
	assertTotalsEqual(t, "após 2º upsert (substituição, não soma)", got2, want)
}

// TestUsageLogRepo_LastRolledUpClosedHour valida o watermark da guarda de
// lacuna: max(bucket_hour) anterior a `before`; inválido quando não há rollup.
func TestUsageLogRepo_LastRolledUpClosedHour(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := execRaw(ctx, dsn, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("setup drop: %v", err)
	}
	if err := RunMigrations(ctx, dsn, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	defer pool.Close()

	repo := NewUsageLogRepo(pool)
	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC) // 09:00

	got, err := repo.LastRolledUpClosedHour(ctx, 1, tsUTC(base))
	if err != nil {
		t.Fatalf("fresh: %v", err)
	}
	if got.Valid {
		t.Errorf("fresh: watermark = %v, want inválido (sem rollups)", got.Time)
	}

	// Rollups nos buckets 06:00 e 08:00 (hora 07 sem rollup — lacuna real).
	row := RollupRow{OrganizationID: 1, UserID: 1, ProviderID: 1, Model: "m", RequestCount: 1}
	for _, h := range []time.Duration{-3 * time.Hour, -1 * time.Hour} {
		row.BucketHour = tsUTC(base.Add(h))
		if err := repo.UpsertRollups(ctx, []RollupRow{row}); err != nil {
			t.Fatalf("UpsertRollups seed: %v", err)
		}
	}

	for _, tc := range []struct {
		before   time.Time
		want     time.Time
		wantPass bool
	}{
		{before: base, want: base.Add(-time.Hour), wantPass: true},                         // 09:00 → 08:00
		{before: base.Add(-time.Hour), want: base.Add(-3 * time.Hour), wantPass: true},     // 08:00 → 06:00
		{before: base.Add(-2 * time.Hour), want: base.Add(-3 * time.Hour), wantPass: true}, // 07:00 → 06:00
		{before: base.Add(-3 * time.Hour), wantPass: false},                                // 06:00 → nada antes
	} {
		got, err := repo.LastRolledUpClosedHour(ctx, 1, tsUTC(tc.before))
		if err != nil {
			t.Fatalf("before=%v: %v", tc.before, err)
		}
		if got.Valid != tc.wantPass {
			t.Errorf("before=%v: valid = %v, want %v", tc.before, got.Valid, tc.wantPass)
		}
		if tc.wantPass && !got.Time.UTC().Equal(tc.want) {
			t.Errorf("before=%v: watermark = %v, want %v", tc.before, got.Time.UTC(), tc.want)
		}
	}
}

// TestUsageLogRepo_RebuildRollups valida o rebuild histórico: rollups envenenados
// (inflados + modelo fantasma) são descartados pelo TRUNCATE e substituídos pela
// agregação exata de usage_logs em ≥2 horas distintas, batendo com a agregação
// SQL direta linha a linha (EXCEPT nas duas direções).
func TestUsageLogRepo_RebuildRollups(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := execRaw(ctx, dsn, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("setup drop: %v", err)
	}
	if err := RunMigrations(ctx, dsn, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	defer pool.Close()

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC) // 09:00
	since := base.Add(-3 * time.Hour)                     // cobre horas 06..10

	// Logs em 3 horas distintas × 2 usuários × 2 provedores × 2 modelos,
	// com alguns erros 500. FKs de usage_logs são lógicas — IDs arbitrários.
	groups := 0
	for _, h := range []time.Duration{-2 * time.Hour, -1 * time.Hour, 0} {
		for _, u := range []int64{1, 2} {
			for _, p := range []int64{1, 2} {
				for _, m := range []string{"glm-5.4", "kimi-k3"} {
					groups++
					for i := range 3 {
						status := 200
						if i == 2 && u == 2 {
							status = 500
						}
						created := base.Add(h).Add(time.Duration(i+1) * time.Minute)
						if err := insertUsageLogFull(ctx, pool, 1, u, 1, p, m,
							100+int(u)+int(p), 50, 10, status, 200, created); err != nil {
							t.Fatalf("seed: %v", err)
						}
					}
				}
			}
		}
	}

	// Envenena os rollups ANTES do rebuild: agregados inflados (3×) e um
	// modelo fantasma sem nenhum log — ambos devem sumir no TRUNCATE.
	repo := NewUsageLogRepo(pool)
	poison := []RollupRow{
		{OrganizationID: 1, UserID: 1, ProviderID: 1, Model: "glm-5.4",
			BucketHour: tsUTC(base), RequestCount: 999, PromptTokens: 999, CompletionTokens: 999,
			CachedTokens: 999, TotalTokens: 999, ErrorCount: 9, TotalLatencyMS: 999},
		{OrganizationID: 1, UserID: 1, ProviderID: 1, Model: "modelo-fantasma",
			BucketHour: tsUTC(base), RequestCount: 42, TotalLatencyMS: 42},
	}
	if err := repo.UpsertRollups(ctx, poison); err != nil {
		t.Fatalf("poison upsert: %v", err)
	}

	rows, err := repo.RebuildRollups(ctx, tsUTC(since))
	if err != nil {
		t.Fatalf("RebuildRollups: %v", err)
	}
	if rows != int64(groups) {
		t.Errorf("rows = %d, want %d (um rollup por grupo×bucket)", rows, groups)
	}

	// Diferença bidirecional rollup ↔ agregação direta dos logs: zero nos
	// dois sentidos = cada linha bate (valores e dimensões) e nada falta.
	const diffQ = `
		SELECT COUNT(*) FROM (
			SELECT organization_id, user_id, provider_id, model, bucket_hour,
			       request_count, prompt_tokens, completion_tokens, cached_tokens,
			       total_tokens, error_count, total_latency_ms
			FROM usage_rollups
			EXCEPT
			SELECT organization_id, user_id, provider_id, model,
			       date_trunc('hour', created_at), COUNT(*),
			       COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0),
			       COALESCE(SUM(cached_tokens), 0), COALESCE(SUM(total_tokens), 0),
			       COUNT(*) FILTER (WHERE status_code >= 400), COALESCE(SUM(latency_ms), 0)
			FROM usage_logs
			WHERE created_at >= $1
			GROUP BY 1, 2, 3, 4, 5
		) rollup_only`
	const diffQReverse = `
		SELECT COUNT(*) FROM (
			SELECT organization_id, user_id, provider_id, model,
			       date_trunc('hour', created_at), COUNT(*),
			       COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0),
			       COALESCE(SUM(cached_tokens), 0), COALESCE(SUM(total_tokens), 0),
			       COUNT(*) FILTER (WHERE status_code >= 400), COALESCE(SUM(latency_ms), 0)
			FROM usage_logs
			WHERE created_at >= $1
			GROUP BY 1, 2, 3, 4, 5
			EXCEPT
			SELECT organization_id, user_id, provider_id, model, bucket_hour,
			       request_count, prompt_tokens, completion_tokens, cached_tokens,
			       total_tokens, error_count, total_latency_ms
			FROM usage_rollups
		) log_only`

	var extra, missing int64
	if err := pool.QueryRow(ctx, diffQ, tsUTC(since)).Scan(&extra); err != nil {
		t.Fatalf("diff rollup→logs: %v", err)
	}
	if extra != 0 {
		t.Errorf("rollups com valor sem correspondência nos logs: %d linhas (envenenados sobreviveram?)", extra)
	}
	if err := pool.QueryRow(ctx, diffQReverse, tsUTC(since)).Scan(&missing); err != nil {
		t.Fatalf("diff logs→rollup: %v", err)
	}
	if missing != 0 {
		t.Errorf("logs agregados ausentes nos rollups: %d linhas", missing)
	}

	// Idempotência do rebuild: rodar de novo produz o mesmo estado e a mesma
	// contagem.
	rows2, err := repo.RebuildRollups(ctx, tsUTC(since))
	if err != nil {
		t.Fatalf("RebuildRollups #2: %v", err)
	}
	if rows2 != rows {
		t.Errorf("rows #2 = %d, want %d (rebuild idempotente)", rows2, rows)
	}
	if extra2 := rollupTotals(ctx, t, pool); extra2[0] != int64(groups*3) {
		t.Errorf("request_count total = %d, want %d (3 logs por grupo)", extra2[0], groups*3)
	}
}
