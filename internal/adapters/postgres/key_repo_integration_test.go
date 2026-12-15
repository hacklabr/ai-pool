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
	"github.com/jackc/pgx/v5/pgtype"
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

// TestKeyRepo_ListToReactivate_SkipsManualDisabled (RF-22, #68): a fila do
// agendador e a reativação lazy só pegam auto_disabled com data — uma chave
// manual_disabled nunca é listada nem devolvida. Isso vale inclusive para uma
// manual_disabled com disabled_until NO PASSADO, gravada direto em SQL (estado
// que a aplicação não produz — TransitionToManualDisabled zera a data —, mas
// que prova que o filtro é por status, não só pela data NULL). A auto_disabled
// com data passada continua listada (sem regressão). Mesmo padrão dos testes
// de integração: requer AIPP_TEST_DB apontando para um PostgreSQL descartável.
func TestKeyRepo_ListToReactivate_SkipsManualDisabled(t *testing.T) {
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
	past := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	future := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)

	// (a) auto_disabled com data passada: é a fila do agendador.
	autoID := newKey("auto-vencida")
	if err := repo.TransitionToAutoDisabled(ctx, orgID, autoID, domain.ReasonQuotaExceeded, past, 1, 1, nil); err != nil {
		t.Fatalf("transition auto: %v", err)
	}
	// (b) o caminho da #68: auto_disabled → manual pelo handler. A transição
	// zera a data e grava motivo manual.
	manualID := newKey("manual-pelo-handler")
	if err := repo.TransitionToAutoDisabled(ctx, orgID, manualID, domain.ReasonQuotaExceeded, past, 1, 1, nil); err != nil {
		t.Fatalf("transition manual (auto): %v", err)
	}
	if err := repo.TransitionToManualDisabled(ctx, orgID, manualID); err != nil {
		t.Fatalf("transition manual: %v", err)
	}
	// (c) manual_disabled com data NO PASSADO, gravada direto em SQL.
	forcedID := newKey("manual-com-data-forcada")
	if _, err := pool.Exec(ctx, `
		UPDATE provider_keys
		SET status = 'manual_disabled', disabled_reason = 'manual', disabled_at = now(), disabled_until = $2
		WHERE id = $1`, int64(forcedID), past); err != nil {
		t.Fatalf("force manual with past date: %v", err)
	}
	// (d) auto_disabled com data futura: ainda não é candidata.
	futureID := newKey("auto-futura")
	if err := repo.TransitionToAutoDisabled(ctx, orgID, futureID, domain.ReasonQuotaExceeded, future, 1, 1, nil); err != nil {
		t.Fatalf("transition future: %v", err)
	}

	// Fila do agendador: só (a) — status manual_disabled fora, mesmo com data.
	cands, err := repo.ListToReactivate(ctx, orgID, 50)
	if err != nil {
		t.Fatalf("ListToReactivate: %v", err)
	}
	if len(cands) != 1 || cands[0].KeyID != autoID || cands[0].ProviderID != domain.ID(provID) {
		t.Fatalf("ListToReactivate = %+v, want só a auto-vencida {%d %d}", cands, autoID, provID)
	}

	// Reativação lazy: idem — devolve só (a).
	ids, err := repo.ReactivateExpiredKeys(ctx, orgID, time.Now())
	if err != nil {
		t.Fatalf("ReactivateExpiredKeys: %v", err)
	}
	if len(ids) != 1 || ids[0] != autoID {
		t.Fatalf("ReactivateExpiredKeys = %v, want só a auto-vencida [%d]", ids, autoID)
	}

	// Estado final: (a) voltou enabled; as duas manual_disabled estão intactas
	// — (b) sem data, (c) com a data passada que NUNCA a devolve — e a futura
	// segue auto_disabled com a data dela.
	type row struct {
		status string
		reason string
		until  *time.Time
	}
	load := func(id domain.ID) row {
		t.Helper()
		var r row
		var reason pgtype.Text
		var until pgtype.Timestamptz
		if err := pool.QueryRow(ctx, `
			SELECT status, disabled_reason, disabled_until FROM provider_keys WHERE id = $1`, int64(id)).
			Scan(&r.status, &reason, &until); err != nil {
			t.Fatalf("select key %d: %v", id, err)
		}
		r.reason = reason.String
		r.until = timestamptzToPtr(until)
		return r
	}
	if r := load(autoID); r.status != string(domain.KeyStatusEnabled) || r.until != nil {
		t.Errorf("auto-vencida = %+v, want enabled sem data", r)
	}
	if r := load(manualID); r.status != string(domain.KeyStatusManualDisabled) || r.reason != string(domain.ReasonManual) || r.until != nil {
		t.Errorf("manual-pelo-handler = %+v, want manual_disabled/manual sem data", r)
	}
	if r := load(forcedID); r.status != string(domain.KeyStatusManualDisabled) || r.until == nil || !r.until.Equal(past) {
		t.Errorf("manual-com-data-forcada = %+v, want manual_disabled com a data passada preservada", r)
	}
	if r := load(futureID); r.status != string(domain.KeyStatusAutoDisabled) || r.until == nil || !r.until.Equal(future) {
		t.Errorf("auto-futura = %+v, want auto_disabled com a data futura preservada", r)
	}
}

// TestKeyRepo_ConcurrencyWaitCap (RF-21, #67): o teto de espera por vaga por
// chave grava em concurrency_wait_cap_ms (arredondado para cima em
// milissegundos; nil → NULL = teto global) e volta em GetByID,
// ListUsableByProvider e ListAll como *time.Duration; o CHECK da coluna
// recusa valor não positivo direto em SQL. Mesmo padrão dos testes de
// integração: requer AIPP_TEST_DB apontando para um PostgreSQL descartável.
func TestKeyRepo_ConcurrencyWaitCap(t *testing.T) {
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

	const orgID = domain.OrganizationID(1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO providers (organization_id, name, slug, base_url)
		VALUES ($1, 'Kimi', 'kimi', 'https://api.moonshot.cn/v1')`, int64(orgID)); err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	var provID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM providers WHERE slug = 'kimi'`).Scan(&provID); err != nil {
		t.Fatalf("select provider: %v", err)
	}

	repo := NewKeyRepo(pool)
	id, err := repo.Create(ctx, &domain.ProviderKey{
		ProviderID: domain.ID(provID), OrgID: orgID, Label: "com teto",
		EncryptedValue: []byte("cifrado"), Status: domain.KeyStatusEnabled,
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	// As três leituras que carregam a coluna.
	loads := map[string]func() (*domain.ProviderKey, error){
		"GetByID": func() (*domain.ProviderKey, error) { return repo.GetByID(ctx, orgID, id) },
		"ListUsableByProvider": func() (*domain.ProviderKey, error) {
			keys, err := repo.ListUsableByProvider(ctx, orgID, domain.ID(provID))
			return firstKey(t, keys, err)
		},
		"ListAll": func() (*domain.ProviderKey, error) {
			keys, err := repo.ListAll(ctx, orgID)
			return firstKey(t, keys, err)
		},
	}

	// Sem teto gravado (update completo com nil): NULL nas três leituras.
	if err := repo.UpdateMetadata(ctx, orgID, id, "com teto", nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpdateMetadata (nil): %v", err)
	}
	for name, load := range loads {
		k, err := load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if k.ConcurrencyWaitCap != nil {
			t.Errorf("%s: ConcurrencyWaitCap = %v, want nil (NULL = teto global)", name, *k.ConcurrencyWaitCap)
		}
	}

	// Teto de 90 s: 90000 ms na coluna; 90 s nas três leituras.
	cap := 90 * time.Second
	if err := repo.UpdateMetadata(ctx, orgID, id, "com teto", nil, nil, nil, nil, &cap); err != nil {
		t.Fatalf("UpdateMetadata (90s): %v", err)
	}
	var rawMS int64
	var isNull bool
	if err := pool.QueryRow(ctx, `SELECT concurrency_wait_cap_ms, concurrency_wait_cap_ms IS NULL FROM provider_keys WHERE id = $1`, int64(id)).
		Scan(&rawMS, &isNull); err != nil {
		t.Fatalf("select column: %v", err)
	}
	if isNull || rawMS != 90000 {
		t.Errorf("coluna = %d (null=%v), want 90000", rawMS, isNull)
	}
	for name, load := range loads {
		k, err := load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if k.ConcurrencyWaitCap == nil || *k.ConcurrencyWaitCap != 90*time.Second {
			t.Errorf("%s: ConcurrencyWaitCap = %v, want 90s", name, k.ConcurrencyWaitCap)
		}
	}

	// Limpa de volta para NULL (update completo com nil).
	if err := repo.UpdateMetadata(ctx, orgID, id, "com teto", nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpdateMetadata (limpa): %v", err)
	}
	if k, err := repo.GetByID(ctx, orgID, id); err != nil || k.ConcurrencyWaitCap != nil {
		t.Errorf("GetByID após limpar = (%v, %v), want teto nil", k, err)
	}

	// O CHECK recusa valor não positivo direto em SQL.
	if _, err := pool.Exec(ctx, `UPDATE provider_keys SET concurrency_wait_cap_ms = 0 WHERE id = $1`, int64(id)); err == nil {
		t.Error("UPDATE com concurrency_wait_cap_ms = 0 deveria violar o CHECK (> 0)")
	}
}

// firstKey devolve a primeira chave da lista (ou erro se vazia).
func firstKey(t *testing.T, keys []domain.ProviderKey, err error) (*domain.ProviderKey, error) {
	t.Helper()
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("lista de chaves vazia")
	}
	return &keys[0], nil
}
