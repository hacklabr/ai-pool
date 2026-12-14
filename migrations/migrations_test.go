package migrations

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// =============================================================================
// Testes do par de migrations que amplia o CHECK de disabled_reason para
// `no_plan` (#60) — e da disciplina geral do diretório (pares up/down).
//
// Aqui só o que não depende de banco: o par está no embed.FS e o SQL contém
// o CHECK ampliado e a reversão com reclassificação. A aplicação real (up →
// insert no_plan → down → auth_failed) roda com a build tag `integration`
// (internal/adapters/postgres/migrate_no_plan_integration_test.go).
// =============================================================================

const (
	noPlanUp   = "202612141400_add_key_disabled_reason_no_plan.up.sql"
	noPlanDown = "202612141400_add_key_disabled_reason_no_plan.down.sql"
)

// previousReasons é a lista do CHECK original do schema inicial; noPlanUp tem
// de conter todos eles mais no_plan.
var previousReasons = []string{"manual", "quota_exceeded", "rate_limited", "error_threshold", "auth_failed", "parse_failed_retry"}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(FS, name)
	if err != nil {
		t.Fatalf("migration %s não está no embed.FS: %v", name, err)
	}
	return string(b)
}

// TestMigrations_NoPlan_ParEmbutido: o par up/down está no embed.FS com a
// convenção de nomes {YYYYMMDDHHMM}_{slug}.{up|down}.sql.
func TestMigrations_NoPlan_ParEmbutido(t *testing.T) {
	nameRe := regexp.MustCompile(`^\d{12}_[a-z0-9_]+\.(up|down)\.sql$`)
	for _, name := range []string{noPlanUp, noPlanDown} {
		if !nameRe.MatchString(name) {
			t.Errorf("nome fora da convenção: %s", name)
		}
		if body := readMigration(t, name); strings.TrimSpace(body) == "" {
			t.Errorf("migration %s vazia", name)
		}
	}
}

// TestMigrations_NoPlan_UpAmpliaOCheck: o up derruba o CHECK gerado pelo
// PostgreSQL (provider_keys_disabled_reason_check), recria com o mesmo nome e
// a lista completa — todos os motivos anteriores mais no_plan.
func TestMigrations_NoPlan_UpAmpliaOCheck(t *testing.T) {
	up := readMigration(t, noPlanUp)
	for _, want := range []string{
		"ALTER TABLE provider_keys DROP CONSTRAINT provider_keys_disabled_reason_check;",
		"ADD CONSTRAINT provider_keys_disabled_reason_check CHECK",
		"'no_plan'",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up deveria conter %q; up:\n%s", want, up)
		}
	}
	for _, reason := range previousReasons {
		if !strings.Contains(up, "'"+reason+"'") {
			t.Errorf("up perdeu o motivo anterior %q; up:\n%s", reason, up)
		}
	}
	// Sem DROP CONSTRAINT IF EXISTS: um nome inesperado tem de falhar alto,
	// não deixar o CHECK antigo (que recusa no_plan) vivo em silêncio.
	if strings.Contains(up, "DROP CONSTRAINT IF EXISTS") {
		t.Error("up não deveria usar DROP CONSTRAINT IF EXISTS")
	}
}

// TestMigrations_NoPlan_DownReclassificaERestaura: o down primeiro troca
// no_plan por auth_failed e só depois restaura o CHECK anterior (sem no_plan);
// referencia o arquivo que reverte.
func TestMigrations_NoPlan_DownReclassificaERestaura(t *testing.T) {
	down := readMigration(t, noPlanDown)
	if !strings.Contains(down, "Reverte "+noPlanUp) {
		t.Errorf("down deveria referenciar %s; down:\n%s", noPlanUp, down)
	}
	update := strings.Index(down, "UPDATE provider_keys SET disabled_reason = 'auth_failed' WHERE disabled_reason = 'no_plan';")
	drop := strings.Index(down, "ALTER TABLE provider_keys DROP CONSTRAINT provider_keys_disabled_reason_check;")
	if update < 0 || drop < 0 {
		t.Fatalf("down deveria conter o UPDATE de reclassificação e o DROP do CHECK; down:\n%s", down)
	}
	if update > drop {
		t.Errorf("a reclassificação tem de vir ANTES da restauração do CHECK; down:\n%s", down)
	}
	if strings.Count(down, "'no_plan'") != 1 {
		t.Errorf("'no_plan' deveria aparecer só no WHERE do UPDATE; down:\n%s", down)
	}
	for _, reason := range previousReasons {
		if !strings.Contains(down, "'"+reason+"'") {
			t.Errorf("down deveria restaurar o motivo %q; down:\n%s", reason, down)
		}
	}
}

// TestMigrations_TodoUpTemDown: todo arquivo .up.sql tem o .down.sql com o
// mesmo prefixo, e vice-versa (disciplina de reversibilidade do README).
func TestMigrations_TodoUpTemDown(t *testing.T) {
	names, err := fs.Glob(FS, "*.sql")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		seen[n] = true
	}
	for _, n := range names {
		var pair string
		switch {
		case strings.HasSuffix(n, ".up.sql"):
			pair = strings.TrimSuffix(n, ".up.sql") + ".down.sql"
		case strings.HasSuffix(n, ".down.sql"):
			pair = strings.TrimSuffix(n, ".down.sql") + ".up.sql"
		default:
			t.Errorf("arquivo fora da convenção: %s", n)
			continue
		}
		if !seen[pair] {
			t.Errorf("%s sem par %s", n, pair)
		}
	}
	if !seen[noPlanUp] || !seen[noPlanDown] {
		t.Errorf("par de no_plan ausente do glob: %v", names)
	}
}
