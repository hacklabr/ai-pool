package admin

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// =============================================================================
// Testes da ordenação da tabela de usuários (issue #59, RF-19).
//
// Cobre: parse de ?sort=&order= (padrão, inválidos, case, whitelist), o
// comparador por coluna (NULL de last_login por último nas duas direções,
// desempate por username) e os links/aria-sort pré-computados para o template.
// =============================================================================

// userRow monta uma linha de teste só com username e as três janelas de tokens
// (demais campos zerados).
func userRow(username string, t24, t7, t30 int64) userListRow {
	return userListRow{
		userAdminListItem: userAdminListItem{Username: username},
		Tokens24h:         t24,
		Tokens7d:          t7,
		Tokens30d:         t30,
	}
}

// usernamesOf extrai os usernames na ordem atual das linhas.
func usernamesOf(rows []userListRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Username
	}
	return out
}

// --- Parse de ?sort=&order= --------------------------------------------------

// TestParseUsersSort_Defaults Sem params → username asc (Usuário A→Z).
func TestParseUsersSort_Defaults(t *testing.T) {
	got := parseUsersSort(httptest.NewRequest(http.MethodGet, "/web/admin/users", nil))
	if want := (usersSortSpec{Key: "username", Order: "asc"}); got != want {
		t.Errorf("sem params = %+v, want %+v", got, want)
	}
}

// TestParseUsersSort_Invalidos Coluna fora da whitelist cai no padrão completo
// (inclusive a ordem); ordem inválida com coluna válida cai em asc.
func TestParseUsersSort_Invalidos(t *testing.T) {
	tests := []struct {
		raw                string
		wantKey, wantOrder string
	}{
		{"?sort=hack&order=desc", "username", "asc"},
		{"?sort=password_hash&order=desc", "username", "asc"},
		{"?sort=tokens_31d&order=asc", "username", "asc"},
		{"?sort=&order=desc", "username", "asc"},
		{"?order=desc", "username", "asc"},
		{"?sort=role&order=bogus", "role", "asc"},
		{"?sort=role&order=", "role", "asc"},
		{"?sort=role", "role", "asc"},
	}
	for _, tc := range tests {
		got := parseUsersSort(httptest.NewRequest(http.MethodGet, "/web/admin/users"+tc.raw, nil))
		if got.Key != tc.wantKey || got.Order != tc.wantOrder {
			t.Errorf("%s = {%s %s}, want {%s %s}", tc.raw, got.Key, got.Order, tc.wantKey, tc.wantOrder)
		}
	}
}

// TestParseUsersSort_Case Case e espaços nas pontas não invalidam a ordenação.
func TestParseUsersSort_Case(t *testing.T) {
	got := parseUsersSort(httptest.NewRequest(http.MethodGet,
		"/web/admin/users?sort=%20TOKENS_30D&order=Desc%20", nil))
	if want := (usersSortSpec{Key: "tokens_30d", Order: "desc"}); got != want {
		t.Errorf("case/ espaços = %+v, want %+v", got, want)
	}
}

// TestParseUsersSort_Whitelist Todas as colunas da tabela são aceitas e
// devolvidas normalizadas (minúsculas).
func TestParseUsersSort_Whitelist(t *testing.T) {
	for _, def := range usersSortColumnDefs {
		got := parseUsersSort(httptest.NewRequest(http.MethodGet,
			"/web/admin/users?sort="+def.Key+"&order=desc", nil))
		if got.Key != def.Key || got.Order != "desc" {
			t.Errorf("sort=%s = {%s %s}, want {%s desc}", def.Key, got.Key, got.Order, def.Key)
		}
	}
}

// --- Comparador ----------------------------------------------------------------

// TestSortUsersRows_Username Padrão A→Z sem diferenciar maiúsculas; desc inverte.
func TestSortUsersRows_Username(t *testing.T) {
	rows := []userListRow{userRow("carol", 0, 0, 0), userRow("Bob", 0, 0, 0), userRow("alice", 0, 0, 0)}
	sortUsersRows(rows, normalizeUsersSort("", ""))
	if want := []string{"alice", "Bob", "carol"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("username asc = %v, want %v", usernamesOf(rows), want)
	}
	sortUsersRows(rows, normalizeUsersSort("username", "desc"))
	if want := []string{"carol", "Bob", "alice"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("username desc = %v, want %v", usernamesOf(rows), want)
	}
}

// TestSortUsersRows_Texto Role e Status ordenam pelo texto em asc e desc.
func TestSortUsersRows_Texto(t *testing.T) {
	row := func(username, role, status string) userListRow {
		return userListRow{userAdminListItem: userAdminListItem{Username: username, Role: role, Status: status}}
	}
	rows := []userListRow{row("caio", "user", "active"), row("ana", "admin", "active"), row("bia", "user", "disabled")}
	sortUsersRows(rows, normalizeUsersSort("role", "asc"))
	if want := []string{"ana", "bia", "caio"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("role asc = %v, want %v (admin antes de user)", usernamesOf(rows), want)
	}
	sortUsersRows(rows, normalizeUsersSort("role", "desc"))
	if want := []string{"bia", "caio", "ana"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("role desc = %v, want %v", usernamesOf(rows), want)
	}
	sortUsersRows(rows, normalizeUsersSort("status", "desc"))
	if want := []string{"bia", "ana", "caio"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("status desc = %v, want %v (disabled antes de active)", usernamesOf(rows), want)
	}
}

// TestSortUsersRows_Tokens Cada janela ordena pelo próprio total (desc = maior
// consumidor primeiro).
func TestSortUsersRows_Tokens(t *testing.T) {
	base := []userListRow{
		userRow("ana", 100, 500, 9000),
		userRow("bia", 900, 100, 500),
		userRow("caio", 500, 9000, 100),
	}
	tests := []struct {
		key, order string
		want       []string
	}{
		{"tokens_24h", "desc", []string{"bia", "caio", "ana"}},
		{"tokens_7d", "desc", []string{"caio", "ana", "bia"}},
		{"tokens_30d", "desc", []string{"ana", "bia", "caio"}},
		{"tokens_24h", "asc", []string{"ana", "caio", "bia"}},
	}
	for _, tc := range tests {
		rows := slices.Clone(base)
		sortUsersRows(rows, normalizeUsersSort(tc.key, tc.order))
		if !slices.Equal(usernamesOf(rows), tc.want) {
			t.Errorf("%s %s = %v, want %v", tc.key, tc.order, usernamesOf(rows), tc.want)
		}
	}
}

// TestSortUsersRows_LastLoginNULLPorUltimo Sem login fica por último em asc E
// em desc; quem tem login ordena pela data.
func TestSortUsersRows_LastLoginNULLPorUltimo(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := t0.Add(d); return &v }
	row := func(username string, last *time.Time) userListRow {
		return userListRow{userAdminListItem: userAdminListItem{Username: username, LastLogin: last}}
	}
	base := []userListRow{row("ana", nil), row("bia", at(2*time.Hour)), row("caio", at(time.Hour)), row("davi", nil)}

	rows := slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("last_login", "asc"))
	if want := []string{"caio", "bia", "ana", "davi"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("last_login asc = %v, want %v (NULL por último)", usernamesOf(rows), want)
	}
	rows = slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("last_login", "desc"))
	if want := []string{"bia", "caio", "ana", "davi"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("last_login desc = %v, want %v (NULL por último)", usernamesOf(rows), want)
	}
}

// TestSortUsersRows_CriadoEm Criado em ordena pela data (desc = mais recente primeiro).
func TestSortUsersRows_CriadoEm(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	row := func(username string, createdAt time.Time) userListRow {
		return userListRow{userAdminListItem: userAdminListItem{Username: username, CreatedAt: createdAt}}
	}
	base := []userListRow{row("ana", t0.AddDate(0, 0, 2)), row("bia", t0), row("caio", t0.AddDate(0, 0, 1))}

	rows := slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("created_at", "asc"))
	if want := []string{"bia", "caio", "ana"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("created_at asc = %v, want %v", usernamesOf(rows), want)
	}
	rows = slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("created_at", "desc"))
	if want := []string{"ana", "caio", "bia"}; !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("created_at desc = %v, want %v", usernamesOf(rows), want)
	}
}

// TestSortUsersRows_DesempateUsername Valores iguais na coluna ordenada caem
// em username asc — inclusive quando a direção pedida é desc.
func TestSortUsersRows_DesempateUsername(t *testing.T) {
	base := []userListRow{userRow("caio", 0, 100, 0), userRow("ana", 0, 100, 0), userRow("bia", 0, 100, 0)}
	want := []string{"ana", "bia", "caio"}

	rows := slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("tokens_7d", "desc"))
	if !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("empate em tokens_7d desc = %v, want %v", usernamesOf(rows), want)
	}
	rows = slices.Clone(base)
	sortUsersRows(rows, normalizeUsersSort("tokens_7d", "asc"))
	if !slices.Equal(usernamesOf(rows), want) {
		t.Errorf("empate em tokens_7d asc = %v, want %v", usernamesOf(rows), want)
	}
}

// --- Colunas para o template -------------------------------------------------

// TestUsersSortColumnsFor_Links A coluna ativa ganha Dir/aria-sort e o link
// inverte a direção; as demais apontam para a direção inicial (desc em
// numéricas e datas, asc em texto) — tudo na ordem da tabela.
func TestUsersSortColumnsFor_Links(t *testing.T) {
	cols := usersSortColumnsFor(normalizeUsersSort("tokens_7d", "desc"))

	var keys []string
	for _, c := range cols {
		keys = append(keys, c.Key)
	}
	if want := []string{"username", "role", "status", "last_login", "created_at", "tokens_24h", "tokens_7d", "tokens_30d"}; !slices.Equal(keys, want) {
		t.Fatalf("ordem das colunas = %v, want %v", keys, want)
	}

	byKey := map[string]usersSortColumn{}
	for _, c := range cols {
		byKey[c.Key] = c
	}

	active := byKey["tokens_7d"]
	if active.Dir != "desc" || active.AriaSort != "descending" || active.URL != "?sort=tokens_7d&order=asc" || !active.Numeric {
		t.Errorf("coluna ativa = %+v, want Dir=desc AriaSort=descending URL=?sort=tokens_7d&order=asc Numeric", active)
	}
	if c := byKey["username"]; c.Dir != "" || c.AriaSort != "none" || c.URL != "?sort=username&order=asc" || c.Numeric {
		t.Errorf("username = %+v, want sem direção, aria none, link asc, não numérica", c)
	}
	if c := byKey["tokens_30d"]; c.Dir != "" || c.URL != "?sort=tokens_30d&order=desc" || !c.Numeric {
		t.Errorf("tokens_30d = %+v, want link desc (primeira direção numérica)", c)
	}
	if c := byKey["last_login"]; c.URL != "?sort=last_login&order=desc" || c.Numeric {
		t.Errorf("last_login = %+v, want link desc e não numérica", c)
	}
	if c := byKey["role"]; c.URL != "?sort=role&order=asc" {
		t.Errorf("role = %+v, want link asc (primeira direção de texto)", c)
	}
}

// TestUsersSortColumnsFor_Padrao Sem ordenação na URL a coluna Usuário fica
// ativa em asc e seu link já aponta para desc.
func TestUsersSortColumnsFor_Padrao(t *testing.T) {
	cols := usersSortColumnsFor(normalizeUsersSort("", ""))
	if len(cols) == 0 || cols[0].Key != "username" {
		t.Fatalf("primeira coluna = %+v, want username", cols)
	}
	if c := cols[0]; c.Dir != "asc" || c.AriaSort != "ascending" || c.URL != "?sort=username&order=desc" {
		t.Errorf("username no padrão = %+v, want Dir=asc AriaSort=ascending URL=?sort=username&order=desc", c)
	}
	for _, c := range cols[1:] {
		if c.Dir != "" || c.AriaSort != "none" {
			t.Errorf("%s não deveria estar ativa no padrão: %+v", c.Key, c)
		}
	}
}
