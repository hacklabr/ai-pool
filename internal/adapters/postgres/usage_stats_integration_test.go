//go:build integration

package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// insertUsageLogFull insere uma linha de usage_logs com todas as dimensões
// explícitas (user/key/provider/model são FKs LÓGICAS — o teste cria as
// entidades correspondentes para validar os rótulos resolvidos por JOIN).
func insertUsageLogFull(ctx context.Context, pool *pgxpool.Pool,
	orgID, userID, keyID, providerID int64, model string,
	prompt, completion, cached, status, latencyMS int, createdAt time.Time,
) error {
	const q = `INSERT INTO usage_logs
		(organization_id, user_id, token_id, provider_id, key_id, model,
		 prompt_tokens, completion_tokens, cached_tokens, latency_ms, status_code, created_at)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	_, err := pool.Exec(ctx, q, orgID, userID, providerID, keyID, model,
		prompt, completion, cached, latencyMS, status, createdAt)
	return err
}

// insertReturningID executa um INSERT ... RETURNING id e devolve o id gerado.
func insertReturningID(ctx context.Context, pool *pgxpool.Pool, q string, args ...any) (int64, error) {
	var id int64
	if err := pool.QueryRow(ctx, q+" RETURNING id", args...).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// TestUsageLogRepo_QueryUsageStats valida as três leituras do painel de
// Estatísticas sobre usage_logs (issue #44): breakdown nas 4 dimensões
// (user|key|model|provider) com rótulos resolvidos por JOIN, totais, série
// temporal (hour/day), exclusão da janela [from, to) e isolamento por org.
//
// Antes da correção, a dimensão "model" montava `GROUP BY 0, l.model` —
// PostgreSQL lê o inteiro como posição da lista SELECT e falha com
// "GROUP BY position 0 is not in select list". Este teste exercita exatamente
// esse caminho. Requer AIPP_TEST_DB apontando para um PostgreSQL descartável.
func TestUsageLogRepo_QueryUsageStats(t *testing.T) {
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

	// Entidades para os rótulos dos JOINs (users.provider_keys.providers).
	// Org 1 já existe (seed da migration); org 2 serve para o teste de isolamento.
	org2, err := insertReturningID(ctx, pool, `INSERT INTO organizations (name, slug) VALUES ('Outra Org', 'outra')`)
	if err != nil {
		t.Fatalf("insert org: %v", err)
	}
	users := map[string]int64{}
	for _, u := range []string{"ana", "bia"} {
		id, err := insertReturningID(ctx, pool,
			`INSERT INTO users (organization_id, username, password_hash) VALUES (1, $1, 'x')`, u)
		if err != nil {
			t.Fatalf("insert user %s: %v", u, err)
		}
		users[u] = id
	}
	provs := map[string]int64{}
	for _, p := range []struct{ name, slug string }{{"Z.ai", "zai"}, {"Mistral", "mistral"}} {
		id, err := insertReturningID(ctx, pool,
			`INSERT INTO providers (organization_id, name, slug, base_url) VALUES (1, $1, $2, 'https://example.invalid')`,
			p.name, p.slug)
		if err != nil {
			t.Fatalf("insert provider %s: %v", p.slug, err)
		}
		provs[p.slug] = id
	}
	keys := map[string]int64{}
	for _, k := range []struct {
		label, prov string
	}{{"zai-principal", "zai"}, {"mistral-reserva", "mistral"}} {
		id, err := insertReturningID(ctx, pool,
			`INSERT INTO provider_keys (provider_id, organization_id, label, encrypted_value) VALUES ($1, 1, $2, '\x00')`,
			provs[k.prov], k.label)
		if err != nil {
			t.Fatalf("insert key %s: %v", k.label, err)
		}
		keys[k.label] = id
	}

	// Fixtures: 2 usuários × 2 chaves × 2 provedores × 2 modelos (16 linhas)
	// DENTRO da janela, com tokens distintos por linha (sem empates no ranking)
	// e todas dentro do MESMO bucket horário (série "hour" determinística).
	// Precisão de microssegundos = precisão do TIMESTAMPTZ (comparações de
	// limite da janela ficam exatas).
	now := time.Now().UTC().Truncate(time.Microsecond)
	anchor := now.Add(-2 * time.Hour).Truncate(time.Hour)
	type fx struct {
		user, key, prov string
		model           string
		prompt, compl   int
		cached          int
		status          int
		latency         int
		at              time.Time
		total           int64
	}
	var inside []fx
	i := 0
	for _, u := range []string{"ana", "bia"} {
		for _, k := range []string{"zai-principal", "mistral-reserva"} {
			for _, p := range []string{"zai", "mistral"} {
				for _, m := range []string{"glm-4.6", "glm-4.5-air"} {
					i++
					row := fx{
						user: u, key: k, prov: p, model: m,
						prompt: 100 * i, compl: 10 * i, cached: i,
						status: 200, latency: 10 * i,
						at: anchor.Add(time.Duration(i) * time.Minute),
					}
					row.total = int64(row.prompt + row.compl)
					// Uma linha com erro para exercitar o ErrorCount.
					if i == 7 {
						row.status = 500
					}
					if err := insertUsageLogFull(ctx, pool, 1, users[u], keys[k], provs[p], m,
						row.prompt, row.compl, row.cached, row.status, row.latency, row.at); err != nil {
						t.Fatalf("insert usage_logs #%d: %v", i, err)
					}
					inside = append(inside, row)
				}
			}
		}
	}
	// Linhas FORA da janela: antes de `from`, exatamente em `to` (half-open)
	// e de outra org — nenhuma pode aparecer em nenhuma leitura.
	from := now.Add(-24 * time.Hour)
	for _, at := range []time.Time{from.Add(-time.Hour), now} {
		if err := insertUsageLogFull(ctx, pool, 1, users["ana"], keys["zai-principal"], provs["zai"], "glm-4.6",
			999_000, 999_000, 999_000, 200, 999_999, at); err != nil {
			t.Fatalf("insert fora da janela (%v): %v", at, err)
		}
	}
	if err := insertUsageLogFull(ctx, pool, org2, users["ana"], keys["zai-principal"], provs["zai"], "glm-4.6",
		999_000, 999_000, 999_000, 200, 999_999, anchor.Add(30*time.Minute)); err != nil {
		t.Fatalf("insert outra org: %v", err)
	}

	repo := NewUsageLogRepo(pool)
	f := UsageStatsFilters{OrgID: 1, From: from, To: now}

	// --- Totais ---------------------------------------------------------------
	var wantCount, wantTotal, wantCached, wantErrors, wantLatency int64
	for _, r := range inside {
		wantCount++
		wantTotal += r.total
		wantCached += int64(r.cached)
		wantLatency += int64(r.latency)
		if r.status >= 400 {
			wantErrors++
		}
	}
	totals, err := repo.QueryUsageStatsTotals(ctx, f)
	if err != nil {
		t.Fatalf("QueryUsageStatsTotals: %v", err)
	}
	if totals.RequestCount != wantCount || totals.TotalTokens != wantTotal ||
		totals.CachedTokens != wantCached || totals.ErrorCount != wantErrors {
		t.Errorf("Totals = %+v, want count=%d total=%d cached=%d errors=%d",
			totals, wantCount, wantTotal, wantCached, wantErrors)
	}
	if totals.NonCachedTokens != wantTotal-wantCached {
		t.Errorf("NonCachedTokens = %d, want %d", totals.NonCachedTokens, wantTotal-wantCached)
	}
	if totals.LatencyMaxMS != int64(inside[len(inside)-1].latency) {
		t.Errorf("LatencyMaxMS = %d, want %d", totals.LatencyMaxMS, inside[len(inside)-1].latency)
	}
	if avg := float64(wantLatency) / float64(wantCount); totals.LatencyAvgMS != avg {
		t.Errorf("LatencyAvgMS = %v, want %v", totals.LatencyAvgMS, avg)
	}

	// --- Série temporal -------------------------------------------------------
	for _, bucket := range []string{"hour", "day"} {
		pts, err := repo.QueryUsageStatsTimeSeries(ctx, f, bucket)
		if err != nil {
			t.Fatalf("QueryUsageStatsTimeSeries(%s): %v", bucket, err)
		}
		if len(pts) != 1 {
			t.Fatalf("bucket %s: pontos = %d, want 1 (todas as linhas no mesmo bucket)", bucket, len(pts))
		}
		if pts[0].RequestCount != wantCount || pts[0].TotalTokens != wantTotal ||
			pts[0].CachedTokens != wantCached || pts[0].ErrorCount != wantErrors {
			t.Errorf("bucket %s: ponto = %+v, want count=%d total=%d cached=%d errors=%d",
				bucket, pts[0], wantCount, wantTotal, wantCached, wantErrors)
		}
		if want := anchor.Truncate(time.Hour); bucket == "hour" && !pts[0].Bucket.Equal(want) {
			t.Errorf("bucket hour = %v, want %v", pts[0].Bucket, want)
		}
	}

	// --- Breakdown por dimensão ---------------------------------------------
	// Esperado agregado das fixtures por rótulo: count, total, id.
	type agg struct {
		count, total int64
		id           int64
	}
	want := map[string]map[string]*agg{}
	for _, r := range inside {
		for dim, label := range map[string]string{
			"user": r.user, "key": r.key, "provider": r.prov, "model": r.model,
		} {
			m := want[dim]
			if m == nil {
				m = map[string]*agg{}
				want[dim] = m
			}
			a := m[label]
			if a == nil {
				a = &agg{}
				m[label] = a
			}
			a.count++
			a.total += r.total
		}
		want["user"][r.user].id = users[r.user]
		want["key"][r.key].id = keys[r.key]
		want["provider"][r.prov].id = provs[r.prov]
	}

	for _, dim := range []string{"model", "user", "key", "provider"} {
		rows, err := repo.QueryUsageStatsBreakdown(ctx, f, dim)
		if err != nil {
			t.Fatalf("QueryUsageStatsBreakdown(%s): %v", dim, err)
		}
		if len(rows) != 2 {
			t.Fatalf("dim %s: linhas = %d, want 2 (%v)", dim, len(rows), rows)
		}
		seen := map[string]bool{}
		var prevTotal int64 = -1
		for idx, row := range rows {
			a, ok := want[dim][row.GroupKey]
			if !ok {
				t.Errorf("dim %s: rótulo inesperado %q (linha %d)", dim, row.GroupKey, idx)
				continue
			}
			seen[row.GroupKey] = true
			if row.RequestCount != a.count || row.TotalTokens != a.total {
				t.Errorf("dim %s %q: count=%d total=%d, want count=%d total=%d",
					dim, row.GroupKey, row.RequestCount, row.TotalTokens, a.count, a.total)
			}
			if row.GroupID != a.id {
				t.Errorf("dim %s %q: GroupID = %d, want %d", dim, row.GroupKey, row.GroupID, a.id)
			}
			// Ranking: total_tokens DESC (sem empates nas fixtures).
			if idx > 0 && row.TotalTokens > prevTotal {
				t.Errorf("dim %s: ordem violada — %q (%d) após %d", dim, row.GroupKey, row.TotalTokens, prevTotal)
			}
			prevTotal = row.TotalTokens
		}
		for label := range want[dim] {
			if !seen[label] {
				t.Errorf("dim %s: rótulo %q ausente do resultado", dim, label)
			}
		}
	}

	// Dimensão inválida → erro (nunca SQL montado com input desconhecido).
	if _, err := repo.QueryUsageStatsBreakdown(ctx, f, "bogus; DROP TABLE usage_logs"); err == nil {
		t.Errorf("dimensão inválida deveria retornar erro")
	}
}
