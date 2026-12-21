//go:build integration

package usage

// Testes de integração do RollupJob contra repo real (issue #47): idempotência
// por substituição (AC1), estabilização da hora fechada + parcial fiel (AC2) e
// recuperação de downtime ≥ 1h sem duplicar (AC3).
// Requer AIPP_TEST_DB apontando para um PostgreSQL descartável (padrão dos
// testes de integração de internal/adapters/postgres). Fonte de verdade em
// toda asserção: agregação SQL direta de usage_logs por bucket.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newRollupTestEnv reseta o schema, roda migrations e devolve o pool + repo.
func newRollupTestEnv(t *testing.T, ctx context.Context) (*pgxpool.Pool, RollupJobPort) {
	t.Helper()
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}
	// Reset e migrations via conexão dedicada (padrão dos testes vizinhos).
	resetPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool reset: %v", err)
	}
	if _, err := resetPool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		resetPool.Close()
		t.Fatalf("setup drop: %v", err)
	}
	resetPool.Close()
	if err := postgres.RunMigrations(ctx, dsn, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, postgres.NewUsageLogRepo(pool)
}

// seedLog insere um log de uso em created_at (org/user/provider/key fixos —
// FKs de usage_logs são lógicas; os totais por bucket são o que importa).
func seedLog(ctx context.Context, t *testing.T, pool *pgxpool.Pool, createdAt time.Time, status int) {
	t.Helper()
	const q = `INSERT INTO usage_logs
		(organization_id, user_id, token_id, provider_id, key_id, model,
		 prompt_tokens, completion_tokens, cached_tokens, latency_ms, status_code, created_at)
		VALUES (1, 1, 1, 1, 1, 'glm-5.4', 100, 50, 20, 250, $1, $2)`
	if _, err := pool.Exec(ctx, q, status, createdAt); err != nil {
		t.Fatalf("seed log @%s: %v", createdAt, err)
	}
}

// seedHour insere n logs (1 com erro 500) em minutos distintos da hora bucket.
func seedHour(ctx context.Context, t *testing.T, pool *pgxpool.Pool, bucket time.Time, n int) {
	t.Helper()
	for i := range n {
		status := 200
		if i == n-1 && n >= 3 {
			status = 500
		}
		seedLog(ctx, t, pool, bucket.Add(time.Duration(i+1)*time.Minute), status)
	}
}

// bucketUsage devolve os agregados do bucket informado em usage_rollups.
// found=false se o bucket não existe (nenhum log na hora ⇒ nenhum rollup).
func bucketUsage(ctx context.Context, t *testing.T, pool *pgxpool.Pool, bucket time.Time) (req int64, found bool) {
	t.Helper()
	err := pool.QueryRow(ctx, `
		SELECT request_count FROM usage_rollups
		WHERE organization_id = 1 AND bucket_hour = $1`,
		pgtype.Timestamptz{Time: bucket, Valid: true}).Scan(&req)
	if err == pgx.ErrNoRows {
		return 0, false
	}
	if err != nil {
		t.Fatalf("bucketUsage %s: %v", bucket, err)
	}
	return req, true
}

// assertBucketEquals compara o rollup do bucket com a agregação direta dos
// logs da hora [bucket, bucket+1h) — a fonte de verdade.
func assertBucketEquals(ctx context.Context, t *testing.T, pool *pgxpool.Pool, label string, bucket time.Time) {
	t.Helper()
	var wantReq int64
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM usage_logs
		WHERE created_at >= $1 AND created_at < $2`,
		pgtype.Timestamptz{Time: bucket, Valid: true},
		pgtype.Timestamptz{Time: bucket.Add(time.Hour), Valid: true}).Scan(&wantReq)
	if err != nil {
		t.Fatalf("%s: agregação direta: %v", label, err)
	}
	got, found := bucketUsage(ctx, t, pool, bucket)
	if wantReq == 0 {
		if found {
			t.Errorf("%s: bucket %s existe com req=%d, want inexistente (0 logs)", label, bucket, got)
		}
		return
	}
	if !found {
		t.Fatalf("%s: bucket %s ausente, want req=%d", label, bucket, wantReq)
	}
	if got != wantReq {
		t.Errorf("%s: bucket %s req = %d, want %d (agregação direta dos logs)", label, bucket, got, wantReq)
	}
}

// totalRollupRequests soma request_count de todos os buckets da org.
func totalRollupRequests(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(SUM(request_count),0) FROM usage_rollups`).Scan(&v); err != nil {
		t.Fatalf("totalRollupRequests: %v", err)
	}
	return v
}

// TestRollupJob_Integration_IdempotenteDuasRodadas (AC1): RunOnce duas vezes
// com clock congelado contra repo real — totais idênticos entre rodadas e
// iguais à agregação direta dos logs.
func TestRollupJob_Integration_IdempotenteDuasRodadas(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, repo := newRollupTestEnv(t, ctx)

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC) // hora fechada
	frozen := base.Add(90 * time.Minute)                  // 10:30 — parcial 10:00

	seedHour(ctx, t, pool, base, 7)                // hora 09 fechada
	seedHour(ctx, t, pool, base.Add(time.Hour), 4) // hora 10 parcial

	j := NewRollupJob(repo, 1, time.Minute, slogDiscard())
	j.now = func() time.Time { return frozen }

	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce #1: %v", err)
	}
	total1 := totalRollupRequests(ctx, t, pool)

	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce #2: %v", err)
	}
	total2 := totalRollupRequests(ctx, t, pool)

	if total1 != total2 {
		t.Errorf("total após 2ª rodada = %d, want %d (substituição, não soma)", total2, total1)
	}
	if total1 != 11 {
		t.Errorf("total = %d, want 11 (7+4 logs)", total1)
	}
	assertBucketEquals(ctx, t, pool, "AC1 hora fechada", base)
	assertBucketEquals(ctx, t, pool, "AC1 hora parcial", base.Add(time.Hour))
}

// TestRollupJob_Integration_HoraFechadaEstabiliza (AC2): com o clock avançando,
// a hora fechada estabiliza no valor final e a parcial reflete os logs sem
// re-soma — inclusive após a virada da hora.
func TestRollupJob_Integration_HoraFechadaEstabiliza(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, repo := newRollupTestEnv(t, ctx)

	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC) // hora 09
	h10 := base.Add(time.Hour)

	// Fase A: 5 logs na hora 09 (fechada), 2 na hora 10 (parcial); clock 10:20.
	clock := h10.Add(20 * time.Minute)
	seedHour(ctx, t, pool, base, 5)
	seedLog(ctx, t, pool, h10.Add(1*time.Minute), 200)
	seedLog(ctx, t, pool, h10.Add(2*time.Minute), 200)

	j := NewRollupJob(repo, 1, time.Minute, slogDiscard())
	j.now = func() time.Time { return clock }
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce fase A: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC2 fase A hora fechada", base)
	assertBucketEquals(ctx, t, pool, "AC2 fase A hora parcial", h10)

	// Fase B: clock avança para 10:50 e chegam 3 logs novos na hora 10.
	clock = h10.Add(50 * time.Minute)
	j.now = func() time.Time { return clock }
	seedLog(ctx, t, pool, h10.Add(31*time.Minute), 200)
	seedLog(ctx, t, pool, h10.Add(32*time.Minute), 200)
	seedLog(ctx, t, pool, h10.Add(33*time.Minute), 200)
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce fase B: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC2 fase B hora fechada (inalterada)", base)
	assertBucketEquals(ctx, t, pool, "AC2 fase B hora parcial (5 logs)", h10)

	// Fase C: hora vira — 11:10; hora 10 agora é fechada, 11 é parcial.
	clock = h10.Add(70 * time.Minute)
	j.now = func() time.Time { return clock }
	seedLog(ctx, t, pool, h10.Add(65*time.Minute), 200) // log na hora 11
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce fase C: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC2 fase C hora 09 (estável)", base)
	assertBucketEquals(ctx, t, pool, "AC2 fase C hora 10 (fechada, valor final)", h10)
	assertBucketEquals(ctx, t, pool, "AC2 fase C hora 11 (parcial)", h10.Add(time.Hour))

	// Fase D: outro tick com o mesmo clock — nada muda.
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce fase D: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC2 fase D hora 10 (estabilizada)", h10)
	assertBucketEquals(ctx, t, pool, "AC2 fase D hora 11", h10.Add(time.Hour))
}

// TestRollupJob_Integration_RecuperaHoraFaltante (AC3): rollup para na hora 08
// (downtime durante as horas 09 e 10); o próximo tick recupera a(s) hora(s)
// faltante(s) sem duplicar.
func TestRollupJob_Integration_RecuperaHoraFaltante(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, repo := newRollupTestEnv(t, ctx)

	base := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC) // hora 08
	h09 := base.Add(time.Hour)
	h10 := base.Add(2 * time.Hour)

	seedHour(ctx, t, pool, base, 3) // hora 08
	seedHour(ctx, t, pool, h09, 4)  // hora 09 — será perdida no downtime
	seedHour(ctx, t, pool, h10, 5)  // hora 10

	// Tick normal às 08:20 (watermark vazio → from = 07:00): grava bucket 08.
	clock := base.Add(20 * time.Minute)
	j := NewRollupJob(repo, 1, time.Minute, slogDiscard())
	j.now = func() time.Time { return clock }
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce pré-downtime: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC3 pré-downtime hora 08", base)

	// === DOWNTIME: nenhum tick durante as horas 09 e 10 ===

	// Retoma às 10:40: watermark = 08:00 → from = 09:00 (primeira faltante),
	// limitada a prevHourStart = 10:00. Janela [09:00, 10:40).
	clock = h10.Add(40 * time.Minute)
	j.now = func() time.Time { return clock }
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce pós-downtime: %v", err)
	}
	if got, found := bucketUsage(ctx, t, pool, base); !found || got != 3 {
		t.Errorf("AC3 hora 08 (inalterada pelo downtime): req = %d, found = %v, want 3/true", got, found)
	}
	assertBucketEquals(ctx, t, pool, "AC3 hora 09 recuperada", h09)
	assertBucketEquals(ctx, t, pool, "AC3 hora 10 parcial", h10)
	if total := totalRollupRequests(ctx, t, pool); total != 12 {
		t.Errorf("AC3 total = %d, want 12 (3+4+5 logs, sem duplicar)", total)
	}

	// Tick seguinte no mesmo clock: nada se move (sem duplicação).
	if err := j.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce pós-recuperação: %v", err)
	}
	assertBucketEquals(ctx, t, pool, "AC3 hora 09 após 2º tick", h09)
	assertBucketEquals(ctx, t, pool, "AC3 hora 10 após 2º tick", h10)
	if total := totalRollupRequests(ctx, t, pool); total != 12 {
		t.Errorf("AC3 total após 2º tick = %d, want 12", total)
	}
}
