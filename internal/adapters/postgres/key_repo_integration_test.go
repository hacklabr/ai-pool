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
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestKeyRepo_AdjustAutoDisabled valida o ajuste da data de desbloqueio de uma
// chave já auto_desativada (RF-15): motivo, disabled_until e dica mudam;
// status, contadores e disabled_at ficam; chave fora desse estado (ou de outra
// org) → ErrNotFound sem alterar nada. Segue o padrão dos testes de integração:
// requer AIPP_TEST_DB apontando para um PostgreSQL descartável.
func TestKeyRepo_AdjustAutoDisabled(t *testing.T) {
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
	newKey := func(label string) domain.ID {
		t.Helper()
		id, err := repo.Create(ctx, &domain.ProviderKey{
			ProviderID: domain.ID(provID), OrgID: orgID, Label: label,
			EncryptedValue: []byte("cifrado"), Status: domain.KeyStatusEnabled,
		})
		if err != nil {
			t.Fatalf("create key %s: %v", label, err)
		}
		return id
	}

	// Chave auto_desativada com data PROVISÓRIA (texto do erro) e dica velha.
	provisional := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Microsecond)
	oldHint := "retry-after: 1800"
	keyID := newKey("ajustavel")
	if err := repo.TransitionToAutoDisabled(ctx, orgID, keyID, domain.ReasonQuotaExceeded, provisional, 5, 5, &oldHint); err != nil {
		t.Fatalf("transition: %v", err)
	}
	// Chave em outro estado (enabled): não é ajustável por este método.
	enabledID := newKey("ativa")

	// Colunas que NÃO devem mudar.
	var disabledAtBefore time.Time
	if err := pool.QueryRow(ctx, `SELECT disabled_at FROM provider_keys WHERE id = $1`, int64(keyID)).Scan(&disabledAtBefore); err != nil {
		t.Fatalf("select disabled_at: %v", err)
	}

	// 1. Ajuste propriamente dito: data real (mais tardia), mesmo motivo, dica nova.
	real := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Microsecond)
	newHint := "janela semanal esgotada (leitura da API)"
	if err := repo.AdjustAutoDisabled(ctx, orgID, keyID, domain.ReasonQuotaExceeded, real, &newHint); err != nil {
		t.Fatalf("AdjustAutoDisabled: %v", err)
	}
	var (
		gotStatus, gotReason, gotHint string
		gotUntil, gotDisabledAt       time.Time
		gotErrCount, gotConsec        int
	)
	if err := pool.QueryRow(ctx, `
		SELECT status, disabled_reason, COALESCE(last_error_hint, ''), disabled_until, disabled_at,
		       error_count, consecutive_errors
		FROM provider_keys WHERE id = $1`, int64(keyID)).
		Scan(&gotStatus, &gotReason, &gotHint, &gotUntil, &gotDisabledAt, &gotErrCount, &gotConsec); err != nil {
		t.Fatalf("select após ajuste: %v", err)
	}
	if gotStatus != string(domain.KeyStatusAutoDisabled) {
		t.Errorf("status = %s, want auto_disabled (não muda)", gotStatus)
	}
	if gotReason != string(domain.ReasonQuotaExceeded) {
		t.Errorf("disabled_reason = %s, want quota_exceeded", gotReason)
	}
	if !gotUntil.Equal(real) {
		t.Errorf("disabled_until = %v, want %v", gotUntil, real)
	}
	if gotHint != newHint {
		t.Errorf("last_error_hint = %q, want %q", gotHint, newHint)
	}
	if !gotDisabledAt.Equal(disabledAtBefore) {
		t.Errorf("disabled_at mudou: %v → %v", disabledAtBefore, gotDisabledAt)
	}
	if gotErrCount != 5 || gotConsec != 5 {
		t.Errorf("contadores mudaram: error_count=%d consecutive=%d, want 5/5", gotErrCount, gotConsec)
	}

	// 2. Dica nil limpa a coluna.
	if err := repo.AdjustAutoDisabled(ctx, orgID, keyID, domain.ReasonQuotaExceeded, real, nil); err != nil {
		t.Fatalf("AdjustAutoDisabled (hint nil): %v", err)
	}
	var hintNull bool
	if err := pool.QueryRow(ctx, `SELECT last_error_hint IS NULL FROM provider_keys WHERE id = $1`, int64(keyID)).Scan(&hintNull); err != nil {
		t.Fatalf("select hint: %v", err)
	}
	if !hintNull {
		t.Error("hint nil deveria limpar last_error_hint")
	}

	// 3. Chave em outro estado → ErrNotFound e nada muda.
	if err := repo.AdjustAutoDisabled(ctx, orgID, enabledID, domain.ReasonQuotaExceeded, real, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("chave enabled: err = %v, want ErrNotFound", err)
	}
	var enabledStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM provider_keys WHERE id = $1`, int64(enabledID)).Scan(&enabledStatus); err != nil {
		t.Fatalf("select enabled: %v", err)
	}
	if enabledStatus != string(domain.KeyStatusEnabled) {
		t.Errorf("chave enabled teve status alterado: %s", enabledStatus)
	}

	// 4. Outra org → ErrNotFound (multi-tenant).
	if err := repo.AdjustAutoDisabled(ctx, orgID+1, keyID, domain.ReasonQuotaExceeded, real, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("outra org: err = %v, want ErrNotFound", err)
	}

	// 5. Chave inexistente → ErrNotFound.
	if err := repo.AdjustAutoDisabled(ctx, orgID, domain.ID(999999), domain.ReasonQuotaExceeded, real, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("chave inexistente: err = %v, want ErrNotFound", err)
	}
}
