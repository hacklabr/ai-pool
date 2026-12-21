//go:build integration

package postgres

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Testes de integração da manutenção de partições de usage_logs (issue #6).
// Requer AIPP_TEST_DB apontando para um PostgreSQL 16 DESCARTÁVEL — o setup
// derruba o schema public e reaplica as migrations (padrão dos testes vizinhos).

// testLogIDSeq gera ids explícitos para inserts DIRETOS em partições-filha:
// diferente do pai, as partições não herdam a propriedade IDENTITY (insert
// direto sem id viola NOT NULL). Offset alto evita colisão com ids gerados
// pela sequence do pai (1, 2, 3, ...) dentro do mesmo teste.
var testLogIDSeq int64 = 9000

// insertMinimalUsageLog insere a linha mínima válida (colunas NOT NULL sem
// default) diretamente na TABELA ALVO (usage_logs_default ou uma partição
// filha — insert direto não passa pelo roteamento do pai) e devolve o id.
func insertMinimalUsageLog(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string, createdAt time.Time) int64 {
	t.Helper()
	id := atomic.AddInt64(&testLogIDSeq, 1)
	err := pool.QueryRow(ctx, fmt.Sprintf(
		`INSERT INTO %s (id, user_id, token_id, provider_id, key_id, model, created_at)
		 VALUES ($1, 1, 1, 1, 1, 'test-model', $2) RETURNING id`, table), id, createdAt).Scan(&id)
	if err != nil {
		t.Fatalf("insert into %s: %v", table, err)
	}
	return id
}

// insertMinimalUsageLogViaParent insere pelo PAI (rota normal do app): sem id
// explícito — GENERATED ALWAYS AS IDENTITY rejeita valor no pai, e o
// roteamento para a partição filha o preenche. O caller deve garantir que a
// partição do período existe (senão o insert cai na DEFAULT).
func insertMinimalUsageLogViaParent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, createdAt time.Time) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(ctx,
		`INSERT INTO usage_logs (user_id, token_id, provider_id, key_id, model, created_at)
		 VALUES (1, 1, 1, 1, 'test-model', $1) RETURNING id`, createdAt).Scan(&id)
	if err != nil {
		t.Fatalf("insert via parent: %v", err)
	}
	return id
}

// setupPartitionsTestDB reinicia o schema e devolve o pool.
func setupPartitionsTestDB(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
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
	t.Cleanup(pool.Close)
	return pool
}

// listPartitionNames devolve os nomes das partições filhas de usage_logs
// (inclusive a default), pela mesma consulta do repositório + default.
func listPartitionNames(t *testing.T, ctx context.Context, pool *pgxpool.Pool) map[string]bool {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class parent ON parent.oid = i.inhparent
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE parent.relname = 'usage_logs'`)
	if err != nil {
		t.Fatalf("list partitions: %v", err)
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan partition name: %v", err)
		}
		names[n] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return names
}

// tableRowCount conta rows de uma tabela física (nome já validado pelo caller).
func tableRowCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s`, table)).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// monthStartOf devolve a meia-noite UTC do mês de t.
func monthStartOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// === AC1: duas execuções seguidas do ensure são idempotentes ===
func TestEnsureFuturePartitions_Idempotent(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := setupPartitionsTestDB(t, ctx, dsn)
	repo := NewUsageLogRepo(pool)

	first, err := repo.EnsureFuturePartitions(ctx, 2)
	if err != nil {
		t.Fatalf("1a execucao: %v", err)
	}
	// Todas as partições do período devem existir após a 1a rodada.
	now := time.Now().UTC()
	want := map[string]bool{}
	for i := 0; i <= 2; i++ {
		start := monthStartOf(now).AddDate(0, i, 0)
		want[fmt.Sprintf("usage_logs_%04d_%02d", start.Year(), int(start.Month()))] = true
	}
	afterFirst := listPartitionNames(t, ctx, pool)
	for name := range want {
		if !afterFirst[name] {
			t.Fatalf("particao %s nao existe apos 1a execucao (created=%v)", name, first.Created)
		}
	}

	// === Idempotência: 2a execução não falha nem duplica ===
	second, err := repo.EnsureFuturePartitions(ctx, 2)
	if err != nil {
		t.Fatalf("2a execucao (deve ser no-op sem erro): %v", err)
	}
	if len(second.Created) != 0 {
		t.Fatalf("2a execucao recriou participacoes: %v", second.Created)
	}
	if len(second.AlreadyExist) != len(want) {
		t.Fatalf("2a execucao: AlreadyExist=%v, esperava %d periodos", second.AlreadyExist, len(want))
	}
	afterSecond := listPartitionNames(t, ctx, pool)
	if len(afterSecond) != len(afterFirst) {
		t.Fatalf("2a execucao duplicou participacoes: antes=%d depois=%d", len(afterFirst), len(afterSecond))
	}
	for name := range afterFirst {
		if !afterSecond[name] {
			t.Fatalf("particao %s desapareceu na 2a execucao", name)
		}
	}
}

// === AC2: rows pré-existentes na DEFAULT migram para a partição criada sem perda ===
func TestEnsureFuturePartitions_MigratesDefaultRows(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := setupPartitionsTestDB(t, ctx, dsn)
	repo := NewUsageLogRepo(pool)

	// Estado deliberado na DEFAULT: 2 rows do mês corrente (fora de qualquer
	// partição, pois as migrations só criam até 2026-09) + 1 row de um mês
	// FORA da janela do ensure (deve permanecer na DEFAULT). A default só
	// aceita meses SEM partição (violaria a partition constraint) — por isso
	// o mês +6, descoberto por construção (passado das migrations e futuro
	// do ensure).
	now := time.Now().UTC()
	curMonth := monthStartOf(now)
	curName := fmt.Sprintf("usage_logs_%04d_%02d", curMonth.Year(), int(curMonth.Month()))
	otherMonth := curMonth.AddDate(0, 6, 0)
	id1 := insertMinimalUsageLog(t, ctx, pool, "usage_logs_default", now)
	id2 := insertMinimalUsageLog(t, ctx, pool, "usage_logs_default", now.Add(-time.Hour))
	idOld := insertMinimalUsageLog(t, ctx, pool, "usage_logs_default", otherMonth.Add(time.Hour))

	res, err := repo.EnsureFuturePartitions(ctx, 2)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	found := false
	for _, c := range res.Created {
		if c == curName {
			found = true
		}
	}
	if !found {
		t.Fatalf("particao do mes corrente %s nao foi criada: created=%v", curName, res.Created)
	}
	if res.RowsMoved != 2 {
		t.Fatalf("RowsMoved=%d, esperava 2", res.RowsMoved)
	}

	// Sem perda: contagem antes (3) = depois (partição 2 + default 1).
	if got := tableRowCount(t, ctx, pool, curName); got != 2 {
		t.Fatalf("particao %s tem %d rows, esperava 2", curName, got)
	}
	if got := tableRowCount(t, ctx, pool, "usage_logs_default"); got != 1 {
		t.Fatalf("default tem %d rows apos ensure, esperava 1 (mes fora da lista permanece)", got)
	}
	if got := tableRowCount(t, ctx, pool, "usage_logs"); got != 3 {
		t.Fatalf("pai usage_logs tem %d rows, esperava 3 (nenhuma perdida)", got)
	}

	// Ids preservados na migração (GENERATED ALWAYS + OVERRIDING SYSTEM VALUE).
	var gotID1, gotID2 int64
	if err := pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT id FROM %s WHERE created_at >= $1 ORDER BY created_at LIMIT 1`, curName), curMonth).Scan(&gotID2); err != nil {
		t.Fatalf("select moved ids: %v", err)
	}
	if err := pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT id FROM %s WHERE created_at >= $1 ORDER BY created_at DESC LIMIT 1`, curName), curMonth).Scan(&gotID1); err != nil {
		t.Fatalf("select moved ids: %v", err)
	}
	if gotID1 != id1 || gotID2 != id2 {
		t.Fatalf("ids nao preservados: esperava (%d,%d) obtive (%d,%d)", id1, id2, gotID1, gotID2)
	}
	// A row antiga continua na DEFAULT com o mesmo id.
	var gotOld int64
	if err := pool.QueryRow(ctx, `SELECT id FROM usage_logs_default`).Scan(&gotOld); err != nil {
		t.Fatalf("select old default row: %v", err)
	}
	if gotOld != idOld {
		t.Fatalf("row de mes fora da lista foi alterada: esperava id %d, obtive %d", idOld, gotOld)
	}
}

// === AC3: retenção dropa só a partição antiga; default preservada; purga órfãs ===
func TestDropOldPartitions_Retention(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := setupPartitionsTestDB(t, ctx, dsn)
	repo := NewUsageLogRepo(pool)

	now := time.Now().UTC()
	// Partição ANTIGA por DDL direto: mês de now-365d (fim ~335d no passado,
	// sempre < now-90d com retenção 90).
	oldStart := monthStartOf(now.AddDate(-1, 0, 0))
	oldEnd := oldStart.AddDate(0, 1, 0)
	oldName := fmt.Sprintf("usage_logs_%04d_%02d", oldStart.Year(), int(oldStart.Month()))
	// Partição RECENTE por DDL direto: mês anterior ao corrente (fim = início
	// do mês corrente, que está dentro da janela de 90d de retenção).
	prevStart := monthStartOf(now.AddDate(0, -1, 0))
	prevEnd := prevStart.AddDate(0, 1, 0)
	prevName := fmt.Sprintf("usage_logs_%04d_%02d", prevStart.Year(), int(prevStart.Month()))

	bound := func(t2 time.Time) string { return t2.Format("2006-01-02 15:04:05-07") }
	for _, p := range []struct{ name, start, end string }{
		{oldName, bound(oldStart), bound(oldEnd)},
		{prevName, bound(prevStart), bound(prevEnd)},
	} {
		if _, err := pool.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE %s PARTITION OF usage_logs FOR VALUES FROM ('%s') TO ('%s')`,
			p.name, p.start, p.end)); err != nil {
			t.Fatalf("criar particao de teste %s: %v", p.name, err)
		}
	}
	// Uma row dentro da partição antiga (deve sumir com o DROP) e órfãs na
	// DEFAULT: uma fora da janela de retenção (purgada) e uma dentro
	// (preservada). A default só aceita meses SEM partição — por isso os
	// meses são escolhidos descobertos por construção: dois meses ANTES do
	// mês da partição antiga (fora das migrations e do DDL deste teste) e
	// +6mo (depois delas).
	insertMinimalUsageLog(t, ctx, pool, oldName, oldStart.AddDate(0, 0, 5))
	insertMinimalUsageLog(t, ctx, pool, "usage_logs_default", oldStart.AddDate(0, -2, 0).AddDate(0, 0, 2))
	idFresh := insertMinimalUsageLog(t, ctx, pool, "usage_logs_default", monthStartOf(now).AddDate(0, 6, 0).AddDate(0, 0, 2))

	res, err := repo.DropOldPartitions(ctx, 90)
	if err != nil {
		t.Fatalf("drop old partitions: %v", err)
	}

	droppedOld := false
	for _, d := range res.Dropped {
		if d == oldName {
			droppedOld = true
		}
		if d == prevName || d == "usage_logs_default" {
			t.Fatalf("particao recente/default derrupada indevidamente: %v", res.Dropped)
		}
	}
	if !droppedOld {
		t.Fatalf("particao antiga %s nao foi derrupada: dropped=%v", oldName, res.Dropped)
	}
	if res.RowsPurged < 1 {
		t.Fatalf("RowsPurged=%d, esperava >= 1 (orfa antiga na default)", res.RowsPurged)
	}

	after := listPartitionNames(t, ctx, pool)
	if after[oldName] {
		t.Fatalf("particao antiga %s ainda existe apos retention", oldName)
	}
	if !after[prevName] {
		t.Fatalf("particao recente %s foi removida", prevName)
	}
	if !after["usage_logs_default"] {
		t.Fatal("usage_logs_default foi derrupada — PROIBIDO")
	}
	// Row da partição antiga sumiu do pai; orfa fresca continua na default.
	var cntOldMonth, cntDefault int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, oldStart, oldEnd).Scan(&cntOldMonth); err != nil {
		t.Fatalf("count old month: %v", err)
	}
	if cntOldMonth != 0 {
		t.Fatalf("rows antigas sobreviveram ao DROP: %d", cntOldMonth)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_logs_default`).Scan(&cntDefault); err != nil {
		t.Fatalf("count default: %v", err)
	}
	if cntDefault != 1 {
		t.Fatalf("default deveria ter só a orfa fresca (id %d); tem %d", idFresh, cntDefault)
	}
}

// === AC5: insert do mês corrente pós-ensure cai na partição certa ===
func TestInsertCurrentMonth_LandsInPartition(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := setupPartitionsTestDB(t, ctx, dsn)
	repo := NewUsageLogRepo(pool)

	if _, err := repo.EnsureFuturePartitions(ctx, 2); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	// Insert pelo PAI (rota normal do app), created_at do mês corrente.
	now := time.Now().UTC()
	curMonth := monthStartOf(now)
	curName := fmt.Sprintf("usage_logs_%04d_%02d", curMonth.Year(), int(curMonth.Month()))
	insertMinimalUsageLogViaParent(t, ctx, pool, now)

	// tableoid revela a partição física que recebeu a row.
	var landed string
	var cnt int64
	if err := pool.QueryRow(ctx,
		`SELECT tableoid::regclass::text, count(*) FROM usage_logs GROUP BY 1`).Scan(&landed, &cnt); err != nil {
		t.Fatalf("select tableoid: %v", err)
	}
	if landed != curName {
		t.Fatalf("insert caiu em %q, esperava %q", landed, curName)
	}
	if cnt != 1 {
		t.Fatalf("pai usage_logs tem %d rows, esperava 1", cnt)
	}
	if got := tableRowCount(t, ctx, pool, curName); got != 1 {
		t.Fatalf("particao %s tem %d rows, esperava 1", curName, got)
	}
	if got := tableRowCount(t, ctx, pool, "usage_logs_default"); got != 0 {
		t.Fatalf("default deveria estar vazia; tem %d (insert vazou para default)", got)
	}
}
