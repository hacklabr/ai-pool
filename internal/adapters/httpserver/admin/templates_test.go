package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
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

// TestKeyDisabledReasonLabel cobre cada motivo conhecido do domínio e o
// desconhecido (valor cru) — o painel nunca mostra um motivo em branco.
func TestKeyDisabledReasonLabel(t *testing.T) {
	cases := map[domain.KeyDisabledReason]string{
		domain.ReasonManual:           "desativada manualmente",
		domain.ReasonQuotaExceeded:    "cota do plano esgotada",
		domain.ReasonRateLimited:      "limite de requisições",
		domain.ReasonErrorThreshold:   "erros consecutivos",
		domain.ReasonAuthFailed:       "autenticação recusada",
		domain.ReasonParseFailedRetry: "nova tentativa agendada",
		domain.ReasonNoPlan:           "sem plano de código ativo",
		"motivo_do_futuro":            "motivo_do_futuro",
		"":                            "",
	}
	for reason, want := range cases {
		if got := keyDisabledReasonLabel(reason); got != want {
			t.Errorf("keyDisabledReasonLabel(%q) = %q, want %q", reason, got, want)
		}
	}
	// Todo Reason* declarado no domínio tem rótulo próprio (não cai no default).
	for _, reason := range []domain.KeyDisabledReason{
		domain.ReasonManual, domain.ReasonQuotaExceeded, domain.ReasonRateLimited,
		domain.ReasonErrorThreshold, domain.ReasonAuthFailed, domain.ReasonParseFailedRetry,
		domain.ReasonNoPlan,
	} {
		if got := keyDisabledReasonLabel(reason); got == string(reason) {
			t.Errorf("Reason %q sem rótulo (devolveu o valor cru)", reason)
		}
	}
	// O helper do template aceita as formas que o cartão de chave traz.
	fm := templateFuncMap()["keyDisabledReasonLabel"].(func(any) string)
	for _, tc := range []struct {
		name string
		in   any
		want string
	}{
		{"*string", ptrS("no_plan"), "sem plano de código ativo"},
		{"*string nil", (*string)(nil), ""},
		{"string", "auth_failed", "autenticação recusada"},
		{"domínio", domain.ReasonErrorThreshold, "erros consecutivos"},
		{"nil", nil, ""},
		{"tipo inesperado", 42, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fm(tc.in); got != tc.want {
				t.Errorf("keyDisabledReasonLabel(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestTemplateRenderer_Keys_MotivoTraduzido renderiza a página de chaves com
// o motivo vindo como *string (forma do cartão) e confere o rótulo em PT-BR
// na linha "motivo:" — inclusive o no_plan (#60) —, sem o valor cru.
func TestTemplateRenderer_Keys_MotivoTraduzido(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	sess := &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin", CSRFToken: "csrf"}
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: sess, CSRFToken: "csrf", Content: keysContent{
		Keys: []keyListItem{
			{ID: 5, ProviderID: 3, Label: "sem plano", Status: "auto_disabled", DisabledReason: ptrS("no_plan")},
			{ID: 6, ProviderID: 3, Label: "esgotada", Status: "auto_disabled", DisabledReason: ptrS("quota_exceeded"), DisabledUntil: ptrT(time.Now().Add(time.Hour))},
			{ID: 7, ProviderID: 3, Label: "ativa", Status: "enabled"},
		},
		Providers: map[int64]string{3: "zai"},
		KeyUsage:  map[int64]postgres.KeyUsageRow{},
		PlanUsage: map[int64]keyPlanUsage{},
	}}

	var buf strings.Builder
	if err := r.pages["pages/keys.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"motivo: sem plano de código ativo<",
		"motivo: cota do plano esgotada<",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render keys: missing %q", want)
		}
	}
	if strings.Contains(out, "motivo: no_plan") || strings.Contains(out, "motivo: quota_exceeded") {
		t.Error("motivo cru (disabled_reason) não deveria aparecer na linha motivo:")
	}
	// Só as chaves 5 e 6 têm motivo: a linha aparece duas vezes.
	if got := strings.Count(out, "motivo: "); got != 2 {
		t.Errorf("esperava 2 linhas de motivo (chaves 5 e 6); saída tem %d", got)
	}
}

func ptrT(t time.Time) *time.Time { return &t }
