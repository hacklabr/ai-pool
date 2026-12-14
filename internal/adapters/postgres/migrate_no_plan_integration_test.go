//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgxdriver "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigration_NoPlan_DisabledReason valida, num PostgreSQL descartável, a
// migration que amplia o CHECK de disabled_reason para `no_plan` (#60) e as
// duas chamadas do KeyRepo que a regra usa: ApplyTestStatus(ok=false, até nil)
// é a desativação SEM retorno agendado (disabled_until NULL, fora da fila do
// agendador); AdjustAutoDisabled(até = agora) é o que devolve a chave pela
// fila do agendador. Depois: down → as linhas no_plan viram auth_failed e o
// CHECK volta a recusar no_plan; up → versão restaurada.
//
// Requer AIPP_TEST_DB apontando para um PostgreSQL alcançável e descartável
// (NUNCA produção) — mesmo padrão dos outros testes com a tag integration.
//
//	Uso:
//	  export AIPP_TEST_DB="postgres://test:test@localhost:5434/aipp?sslmode=disable"
//	  go test -tags integration ./internal/adapters/postgres/ -run TestMigration_NoPlan
func TestMigration_NoPlan_DisabledReason(t *testing.T) {
	dsn := os.Getenv("AIPP_TEST_DB")
	if dsn == "" {
		t.Skip("AIPP_TEST_DB não definido; pulando teste de integração")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := execRaw(ctx, dsn, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("setup drop: %v", err)
	}
	if err := RunMigrations(ctx, dsn, migrations.FS); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	const wantVersion = uint(202612141400)
	if v, dirty, err := MigrationsVersion(ctx, dsn); err != nil || dirty || v != wantVersion {
		t.Fatalf("versão após up = (%d, dirty=%v, err=%v), want %d limpa", v, dirty, err, wantVersion)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool: %v", err)
	}
	defer pool.Close()

	const orgID = domain.OrganizationID(1) // semeada pela migration inicial
	if _, err := pool.Exec(ctx, `
		INSERT INTO providers (organization_id, name, slug, base_url)
		VALUES ($1, 'Z.ai', 'zai', 'https://api.z.ai/api/coding/paas/v4')`, int64(orgID)); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	var provID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM providers WHERE slug = 'zai'`).Scan(&provID); err != nil {
		t.Fatalf("select provider: %v", err)
	}
	repo := NewKeyRepo(pool)
	keyID, err := repo.Create(ctx, &domain.ProviderKey{
		ProviderID: domain.ID(provID), OrgID: orgID, Label: "sem plano",
		EncryptedValue: []byte("cifrado"), Status: domain.KeyStatusEnabled,
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	// 1. Desativação SEM retorno agendado: ApplyTestStatus(ok=false, até nil)
	//    grava auto_disabled + no_plan + disabled_until NULL.
	hint := "sem plano de código ativo no provedor"
	if err := repo.ApplyTestStatus(ctx, orgID, keyID, false, domain.ReasonNoPlan, nil, &hint); err != nil {
		t.Fatalf("ApplyTestStatus(no_plan): %v", err)
	}
	k, err := repo.GetByID(ctx, orgID, keyID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if k.Status != domain.KeyStatusAutoDisabled || k.DisabledReason == nil || *k.DisabledReason != domain.ReasonNoPlan {
		t.Errorf("status/motivo = %s/%v, want auto_disabled/no_plan", k.Status, k.DisabledReason)
	}
	if k.DisabledUntil != nil {
		t.Errorf("disabled_until = %v, want NULL (sem retorno agendado)", *k.DisabledUntil)
	}
	if k.LastErrorHint == nil || *k.LastErrorHint != hint {
		t.Errorf("last_error_hint = %v, want %q", k.LastErrorHint, hint)
	}
	if k.IsUsable(time.Now().Add(365 * 24 * time.Hour)) {
		t.Error("chave sem retorno agendado nunca é usável pela reativação lazy")
	}
	if due, err := repo.ListToReactivate(ctx, orgID, 50); err != nil {
		t.Fatalf("ListToReactivate: %v", err)
	} else if len(due) != 0 {
		t.Errorf("agendador recebeu %v, want nada (disabled_until NULL)", due)
	}

	// 2. Retorno pela fila do agendador: AdjustAutoDisabled(no_plan, até =
	//    agora) põe a data no passado e a chave entra em ListToReactivate.
	past := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	untilHint := past.Format(time.RFC3339)
	if err := repo.AdjustAutoDisabled(ctx, orgID, keyID, domain.ReasonNoPlan, past, &untilHint); err != nil {
		t.Fatalf("AdjustAutoDisabled: %v", err)
	}
	if k, err = repo.GetByID(ctx, orgID, keyID); err != nil {
		t.Fatalf("GetByID após ajuste: %v", err)
	}
	if k.DisabledUntil == nil || !k.DisabledUntil.Equal(past) || !k.IsUsable(time.Now()) {
		t.Errorf("disabled_until = %v, want %s (vencida)", k.DisabledUntil, past)
	}
	if due, err := repo.ListToReactivate(ctx, orgID, 50); err != nil {
		t.Fatalf("ListToReactivate após ajuste: %v", err)
	} else if len(due) != 1 || due[0].KeyID != keyID {
		t.Errorf("agendador recebeu %v, want a chave %d", due, keyID)
	}

	// 3. Down: as linhas no_plan viram auth_failed — status e data não mudam
	//    (aqui a data é a que o passo 2 gravou) — e o CHECK anterior volta a
	//    recusar no_plan.
	m := newTestMigrator(t, dsn)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if v, dirty, err := MigrationsVersion(ctx, dsn); err != nil || dirty || v != 202609281000 {
		t.Fatalf("versão após down = (%d, dirty=%v, err=%v), want 202609281000 limpa", v, dirty, err)
	}
	var status, reason string
	var until *time.Time
	if err := pool.QueryRow(ctx, `SELECT status, disabled_reason, disabled_until FROM provider_keys WHERE id = $1`, int64(keyID)).
		Scan(&status, &reason, &until); err != nil {
		t.Fatalf("select key após down: %v", err)
	}
	if status != string(domain.KeyStatusAutoDisabled) || reason != string(domain.ReasonAuthFailed) || until == nil || !until.Equal(past) {
		t.Errorf("linha após down = %s/%s/%v, want auto_disabled/auth_failed/%s", status, reason, until, past)
	}
	var pgErr *pgconn.PgError
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET disabled_reason = 'no_plan' WHERE id = $1`, int64(keyID)); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("CHECK anterior deveria recusar no_plan (23514); err = %v", err)
	}

	// 4. Up de novo: a versão volta e o CHECK ampliado aceita no_plan (a
	//    linha reclassificada pelo down não é restaurada — é o esperado).
	if err := m.Steps(1); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if v, dirty, err := MigrationsVersion(ctx, dsn); err != nil || dirty || v != wantVersion {
		t.Fatalf("versão após novo up = (%d, dirty=%v, err=%v), want %d limpa", v, dirty, err, wantVersion)
	}
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET disabled_reason = 'no_plan' WHERE id = $1`, int64(keyID)); err != nil {
		t.Errorf("CHECK ampliado deveria aceitar no_plan: %v", err)
	}
}

// newTestMigrator monta o mesmo golang-migrate de RunMigrations (iofs +
// driver pgx/v5), mas exposto para o teste andar passo a passo (Steps).
func newTestMigrator(t *testing.T, dsn string) *migrate.Migrate {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		db.Close()
		t.Fatalf("source io: %v", err)
	}
	drv, err := pgxdriver.WithInstance(db, &pgxdriver.Config{})
	if err != nil {
		db.Close()
		t.Fatalf("driver: %v", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "aipp", drv)
	if err != nil {
		db.Close()
		t.Fatalf("new: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.Close() // fecha o source e o driver (banco)
		_ = db.Close()
	})
	return m
}
