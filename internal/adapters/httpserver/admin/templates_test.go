package admin

import (
	"strings"
	"testing"
	"time"

	webassets "github.com/hacklabr/ai-pool/web"
)

// TestTemplateRenderer_LoadFromEmbedFS valida que TODOS os templates do
// embed.FS do pacote web carregam sem erro de parse. Isto captura problemas
// de sintaxe Go template, defines faltando, etc., antes de runtime.
//
// Não testa RENDERIZAÇÃO (output HTML) — apenas que o parse não falha.
// Renderização seria testada com golden files (futuro).
func TestTemplateRenderer_LoadFromEmbedFS(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	// Verifica que o conjunto esperado de páginas carregou.
	expectedPages := []string{
		"pages/login.html",
		"pages/dashboard.html",
		"pages/users.html",
		"pages/user_detail.html",
		"pages/providers.html",
		"pages/models.html",
		"pages/keys.html",
		"pages/my_tokens.html",
		"pages/my_usage.html",
		"pages/audit.html",
		"pages/tokens.html",
		"pages/usage_stats.html",
	}
	for _, p := range expectedPages {
		if _, ok := r.pages[p]; !ok {
			t.Errorf("expected page %q in renderer cache; not found", p)
		}
	}
	if len(r.pages) != len(expectedPages) {
		t.Errorf("expected %d pages, got %d (extras or missing)", len(expectedPages), len(r.pages))
	}
}

// TestTemplateRenderer_RenderLogin valida que a página de login renderiza
// sem erro (incluindo o layout base + partials). Verifica que o output
// contém marcações esperadas (title, form).
func TestTemplateRenderer_RenderLogin(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}

	var buf strings.Builder
	data := pageData{Title: "Test Login", ActiveNav: "login"}
	if err := r.pages["pages/login.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render login failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"<!doctype html>",
		"AI Provider Pool",
		"Entrar",
		`name="username"`,
		`name="password"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render login: missing %q in output", want)
		}
	}
}

// TestTemplateRenderer_RenderDashboard valida renderização do dashboard
// com dados fictícios (simula o pageData completo).
func TestTemplateRenderer_RenderDashboard(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}

	// Mock de sessionContext (não precisa de DB real).
	sess := &sessionContext{
		UserID: 1, OrgID: 1, Username: "admin", Role: "admin",
		CSRFToken: "test-csrf",
	}
	data := pageData{
		Title:     "Dashboard",
		ActiveNav: "dashboard",
		User:      sess,
		CSRFToken: "test-csrf",
	}

	var buf strings.Builder
	if err := r.pages["pages/dashboard.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render dashboard failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Dashboard",
		"main.css", // CSS link presente
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render dashboard: missing %q in output", want)
		}
	}
}

// TestTemplateRenderer_RenderUsers valida a renderização da tabela de
// usuários com o payload novo (issue #59, RF-14): cabeçalhos ordenáveis com
// aria-sort e link para a próxima direção, indicador só na coluna ativa e
// colunas de tokens formatadas (pt-BR, zero para sem consumo).
func TestTemplateRenderer_RenderUsers(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}

	sess := &sessionContext{
		UserID: 1, OrgID: 1, Username: "admin", Role: "admin",
		CSRFToken: "test-csrf",
	}
	lastLogin := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	spec := normalizeUsersSort("tokens_7d", "desc")
	content := usersContent{
		Columns: usersSortColumnsFor(spec),
		Users: []userListRow{
			{userAdminListItem: userAdminListItem{ID: 2, Username: "bia", Role: "user", Status: "active", LastLogin: &lastLogin}},
			{userAdminListItem: userAdminListItem{ID: 1, Username: "admin", Role: "admin", Status: "active"},
				Tokens24h: 1_234_567, Tokens7d: 9_876_543, Tokens30d: 12_000_000},
		},
	}
	sortUsersRows(content.Users, spec)

	data := pageData{
		Title:     "Usuários",
		ActiveNav: "users",
		User:      sess,
		CSRFToken: "test-csrf",
		Content:   content,
	}

	var buf strings.Builder
	if err := r.pages["pages/users.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render users failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"Tokens 24h", "Tokens 7d", "Tokens 30d",
		`aria-sort="descending"`,                                 // coluna ativa (tokens_7d desc)
		`aria-sort="none"`,                                       // demais colunas
		`href="?sort=tokens_7d&amp;order=asc"`,                   // ativa: link inverte a direção
		`href="?sort=username&amp;order=asc"`,                    // texto: primeira direção asc
		`href="?sort=tokens_30d&amp;order=desc"`,                 // numérica: primeira direção desc
		`<span aria-hidden="true">▼</span>`,                      // indicador da direção ativa
		`<th scope="col" aria-sort="none" class="u-text-right">`, // cabeçalho numérico
		`<td class="u-text-right">1.234.567</td>`,                // separador pt-BR
		`<td class="u-text-right">0</td>`,                        // sem consumo → 0
		`id="user-row-1"`,
		"(você)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render users: missing %q in output", want)
		}
	}
	if strings.Count(out, `aria-sort="descending"`) != 1 || strings.Contains(out, "▲") {
		t.Errorf("render users: indicador/aria-sort deveria existir só na coluna ativa")
	}
	// Ações continua sem link de ordenação (cabeçalho sem <a>).
	if !strings.Contains(out, `<th scope="col"><span class="u-hidden">Ações</span></th>`) {
		t.Errorf("render users: coluna Ações deveria permanecer não ordenável")
	}
	// Ordem aplicada: maior tokens_7d primeiro.
	if strings.Index(out, `id="user-row-1"`) > strings.Index(out, `id="user-row-2"`) {
		t.Errorf("render users: admin (9.876.543 em 7d) deveria vir antes de bia (0)")
	}
}
