//go:build integration

package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/migrations"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigration_QuotaMonthly_DisabledReason valida, num PostgreSQL
// descartável, a migration que amplia o CHECK de disabled_reason para
// `quota_monthly` (#72) e o que a regra usa em volta dela: a leitura estreita
// da data de renovação do plano (KeyRepo.GetPlanRenewalDate), a desativação
// com o motivo novo (TransitionToAutoDisabled aceita o CHECK ampliado) e a
// devolução pelo caminho do agendador na data (ReactivateExpiredKeys — a chave
// fica fora do pool até a renovação e entra na fila depois dela). Depois:
// down → as linhas quota_monthly viram quota_exceeded e o CHECK volta a
// recusar quota_monthly; up → versão restaurada.
//
// Requer AIPP_TEST_DB apontando para um PostgreSQL alcançável e descartável
// (NUNCA produção) — mesmo padrão dos outros testes com a tag integration.
//
//	Uso:
//	  export AIPP_TEST_DB="postgres://test:test@localhost:5434/aipp?sslmode=disable"
//	  go test -tags integration ./internal/adapters/postgres/ -run TestMigration_QuotaMonthly
func TestMigration_QuotaMonthly_DisabledReason(t *testing.T) {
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
	const wantVersion = uint(202612151942)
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
		VALUES ($1, 'Kimi', 'kimi', 'https://api.kimi.com/coding/v1')`, int64(orgID)); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	var provID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM providers WHERE slug = 'kimi'`).Scan(&provID); err != nil {
		t.Fatalf("select provider: %v", err)
	}
	repo := NewKeyRepo(pool)
	newKey := func(label string, renewal *time.Time) domain.ID {
		t.Helper()
		id, err := repo.Create(ctx, &domain.ProviderKey{
			ProviderID: domain.ID(provID), OrgID: orgID, Label: label,
			EncryptedValue: []byte("cifrado"), Status: domain.KeyStatusEnabled,
			PlanRenewalDate: renewal,
		})
		if err != nil {
			t.Fatalf("create key %q: %v", label, err)
		}
		return id
	}
	renewal := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	anchored := newKey("com renovação", &renewal)
	bare := newKey("sem renovação", nil)

	// 1. Leitura estreita da data de renovação: meia-noite UTC quando
	//    cadastrada, nil quando vazia, ErrNotFound fora da org.
	got, err := repo.GetPlanRenewalDate(ctx, orgID, anchored)
	if err != nil || got == nil || !got.Equal(renewal) || got.Location() != time.UTC {
		t.Errorf("GetPlanRenewalDate(com data) = (%v, %v), want %v UTC", got, err, renewal)
	}
	if got, err = repo.GetPlanRenewalDate(ctx, orgID, bare); err != nil || got != nil {
		t.Errorf("GetPlanRenewalDate(sem data) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err = repo.GetPlanRenewalDate(ctx, orgID+1, anchored); !errors.Is(err, ErrNotFound) || got != nil {
		t.Errorf("GetPlanRenewalDate(outra org) = (%v, %v), want (nil, ErrNotFound)", got, err)
	}

	// 2. Desativação com o motivo novo: o CHECK ampliado aceita quota_monthly,
	//    e a chave NÃO entra na fila do agendador antes da renovação.
	until := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Microsecond)
	hint := until.Format(time.RFC3339)
	if err := repo.TransitionToAutoDisabled(ctx, orgID, anchored, domain.ReasonQuotaMonthly, until, 5, 5, &hint); err != nil {
		t.Fatalf("TransitionToAutoDisabled(quota_monthly): %v", err)
	}
	k, err := repo.GetByID(ctx, orgID, anchored)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if k.Status != domain.KeyStatusAutoDisabled || k.DisabledReason == nil || *k.DisabledReason != domain.ReasonQuotaMonthly {
		t.Errorf("status/motivo = %s/%v, want auto_disabled/quota_monthly", k.Status, k.DisabledReason)
	}
	if k.DisabledUntil == nil || !k.DisabledUntil.Equal(until) {
		t.Errorf("disabled_until = %v, want %v", k.DisabledUntil, until)
	}
	if k.LastErrorHint == nil || *k.LastErrorHint != hint {
		t.Errorf("last_error_hint = %v, want %q", k.LastErrorHint, hint)
	}
	if k.PlanRenewalDate == nil || !k.PlanRenewalDate.Equal(renewal) {
		t.Errorf("plan_renewal_date = %v, want %v (a âncora não é consumida)", k.PlanRenewalDate, renewal)
	}
	if due, err := repo.ListToReactivate(ctx, orgID, 50); err != nil {
		t.Fatalf("ListToReactivate: %v", err)
	} else if len(due) != 0 {
		t.Errorf("agendador recebeu %v antes da renovação, want nada", due)
	}
	if ids, err := repo.ReactivateExpiredKeys(ctx, orgID, until.Add(-time.Second)); err != nil {
		t.Fatalf("ReactivateExpiredKeys(antes): %v", err)
	} else if len(ids) != 0 {
		t.Errorf("reativação lazy antes da data devolveu %v, want nada", ids)
	}
	// Na data: o caminho do agendador devolve a chave — sem exceção para o
	// motivo quota_monthly (é um auto_disabled com data como qualquer outro).
	if ids, err := repo.ReactivateExpiredKeys(ctx, orgID, until.Add(time.Second)); err != nil {
		t.Fatalf("ReactivateExpiredKeys(na data): %v", err)
	} else if len(ids) != 1 || ids[0] != anchored {
		t.Errorf("reativação na data devolveu %v, want [%d]", ids, anchored)
	}

	// 3. Down: as linhas quota_monthly viram quota_exceeded — status e data
	//    não mudam — e o CHECK anterior volta a recusar quota_monthly.
	future := time.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
	if err := repo.TransitionToAutoDisabled(ctx, orgID, bare, domain.ReasonQuotaMonthly, future, 5, 5, &hint); err != nil {
		t.Fatalf("TransitionToAutoDisabled(quota_monthly, sem data): %v", err)
	}
	m := newTestMigrator(t, dsn)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if v, dirty, err := MigrationsVersion(ctx, dsn); err != nil || dirty || v != 202612151844 {
		t.Fatalf("versão após down = (%d, dirty=%v, err=%v), want 202612151844 limpa", v, dirty, err)
	}
	var status, reason string
	var gotUntil *time.Time
	if err := pool.QueryRow(ctx, `SELECT status, disabled_reason, disabled_until FROM provider_keys WHERE id = $1`, int64(bare)).
		Scan(&status, &reason, &gotUntil); err != nil {
		t.Fatalf("select key após down: %v", err)
	}
	if status != string(domain.KeyStatusAutoDisabled) || reason != string(domain.ReasonQuotaExceeded) || gotUntil == nil || !gotUntil.Equal(future) {
		t.Errorf("linha após down = %s/%s/%v, want auto_disabled/quota_exceeded/%v", status, reason, gotUntil, future)
	}
	var pgErr *pgconn.PgError
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET disabled_reason = 'quota_monthly' WHERE id = $1`, int64(bare)); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("CHECK anterior deveria recusar quota_monthly (23514); err = %v", err)
	}
	// O down não toca nos demais motivos: no_plan continua aceito.
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET disabled_reason = 'no_plan' WHERE id = $1`, int64(bare)); err != nil {
		t.Errorf("CHECK restaurado deveria continuar aceitando no_plan: %v", err)
	}

	// 4. Up de novo: a versão volta e o CHECK ampliado aceita quota_monthly (a
	//    linha reclassificada pelo down não é restaurada — é o esperado).
	if err := m.Steps(1); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if v, dirty, err := MigrationsVersion(ctx, dsn); err != nil || dirty || v != wantVersion {
		t.Fatalf("versão após novo up = (%d, dirty=%v, err=%v), want %d limpa", v, dirty, err, wantVersion)
	}
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET disabled_reason = 'quota_monthly' WHERE id = $1`, int64(bare)); err != nil {
		t.Errorf("CHECK ampliado deveria aceitar quota_monthly: %v", err)
	}
}
