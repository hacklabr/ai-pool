package admin

import (
	"fmt"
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

// TestTemplateRenderer_RenderUsers valida a renderização da tabela de
// usuários com o payload novo (issue #59, RF-19): cabeçalhos ordenáveis com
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
		domain.ReasonQuotaMonthly:     "cota mensal da assinatura esgotada",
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
		domain.ReasonNoPlan, domain.ReasonQuotaMonthly,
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
		{"*string quota_monthly (#72)", ptrS("quota_monthly"), "cota mensal da assinatura esgotada"},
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
	content := data.Content.(keysContent)
	for i := range content.Keys {
		content.Keys[i].Return = newKeyReturnView(content.Keys[i], nil, false)
	}
	data.Content = content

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

// TestTemplateRenderer_Keys_ActionButtonsByStatus (RF-22, #68): "Desativar"
// aparece na chave ativa E na auto-desativada (mesmo markup e confirm); "Forçar
// reativação" aparece na auto-desativada (lado a lado com "Desativar") e na
// desativada manualmente — e só nelas. A legenda de "Auto-desativada" avisa
// que o admin pode desativá-la de vez.
func TestTemplateRenderer_Keys_ActionButtonsByStatus(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	sess := &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin", CSRFToken: "csrf"}
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: sess, CSRFToken: "csrf", Content: keysContent{
		Keys: []keyListItem{
			{ID: 5, ProviderID: 3, Label: "ativa", Status: "enabled"},
			{ID: 6, ProviderID: 3, Label: "auto", Status: "auto_disabled", DisabledReason: ptrS("quota_exceeded"), DisabledUntil: ptrT(time.Now().Add(time.Hour))},
			{ID: 7, ProviderID: 3, Label: "manual", Status: "manual_disabled", DisabledReason: ptrS("manual")},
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

	if !strings.Contains(out, "reativa na data agendada — ou o admin desativa de vez.") {
		t.Error("legenda de Auto-desativada deveria mencionar que o admin pode desativá-la de vez")
	}

	// Botões por status: (chave, tem Desativar, tem Forçar reativação).
	cases := []struct {
		id            int64
		wantDisable   bool
		wantForceEnbl bool
	}{
		{5, true, false}, // ativa: só Desativar, como hoje
		{6, true, true},  // auto-desativada: os dois, lado a lado
		{7, false, true}, // manual: só Forçar reativação
	}
	for _, c := range cases {
		row := keyRowHTML(t, out, c.id)
		if got := strings.Contains(row, fmt.Sprintf("/keys/%d/force-disable", c.id)); got != c.wantDisable {
			t.Errorf("chave %d: botão Desativar presente = %v, want %v", c.id, got, c.wantDisable)
		}
		if got := strings.Contains(row, fmt.Sprintf("/keys/%d/force-enable", c.id)); got != c.wantForceEnbl {
			t.Errorf("chave %d: botão Forçar reativação presente = %v, want %v", c.id, got, c.wantForceEnbl)
		}
	}

	// Na auto-desativada o "Desativar" é o mesmo da chave ativa (endpoint,
	// confirm e CSRF idênticos), e o "Forçar reativação" mantém o seu.
	auto := keyRowHTML(t, out, 6)
	for _, want := range []string{
		`hx-post="/api/web/admin/keys/6/force-disable"`,
		`hx-confirm="Desativar manualmente a chave 'auto'?"`,
		`hx-post="/api/web/admin/keys/6/force-enable"`,
		`hx-confirm="Forçar reativação da chave 'auto'? Erros serão zerados."`,
	} {
		if !strings.Contains(auto, want) {
			t.Errorf("cartão auto-desativado: ausente %q", want)
		}
	}
	// Desativar vem antes de Forçar reativação (lado a lado, na ordem do
	// template).
	if i, j := strings.Index(auto, "/force-disable"), strings.Index(auto, "/force-enable"); i > j {
		t.Errorf("cartão auto-desativado: Desativar deveria vir antes de Forçar reativação")
	}

	// Totais na página: 2 Desativar (5 e 6) e 2 Forçar reativação (6 e 7).
	if got := strings.Count(out, "/force-disable"); got != 2 {
		t.Errorf("botões Desativar = %d, want 2", got)
	}
	if got := strings.Count(out, "/force-enable"); got != 2 {
		t.Errorf("botões Forçar reativação = %d, want 2", got)
	}
}

// TestKeysUnavailablePredicate define o único predicado usado pela contagem e
// pelas linhas: manual sempre fica recolhida; auto-disabled só com no_plan.
func TestKeysUnavailablePredicate(t *testing.T) {
	content := keysContent{Keys: []keyListItem{
		{ID: 1, Status: string(domain.KeyStatusEnabled)},
		{ID: 2, Status: string(domain.KeyStatusManualDisabled)},
		{ID: 3, Status: string(domain.KeyStatusAutoDisabled), NoPlan: true},
		{ID: 4, Status: string(domain.KeyStatusAutoDisabled), NoPlan: false},
		{ID: 5, Status: string(domain.KeyStatusAutoDisabled), NoPlan: true},
	}}
	want := []bool{false, true, true, false, true}
	for i, key := range content.Keys {
		if got := key.Unavailable(); got != want[i] {
			t.Errorf("chave %d: Unavailable() = %v, want %v", key.ID, got, want[i])
		}
	}
	if got := content.UnavailableCount(); got != 3 {
		t.Errorf("UnavailableCount() = %d, want 3", got)
	}
}

// TestTemplateRenderer_Keys_UnavailableRowsAndDisclosures valida a estrutura da
// R25 com o renderer real: linhas indisponíveis continuam no DOM sob controle
// CSS do checkbox e cada linha tem um disclosure Alpine naturalmente tabbable.
func TestTemplateRenderer_Keys_UnavailableRowsAndDisclosures(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	content := keysContent{
		Keys: []keyListItem{
			{ID: 1, ProviderID: 3, Label: "ativa", Status: "enabled"},
			{ID: 2, ProviderID: 3, Label: "manual", Status: "manual_disabled", DisabledReason: ptrS("manual")},
			{ID: 3, ProviderID: 3, Label: "sem plano", Status: "auto_disabled", NoPlan: true},
			{ID: 4, ProviderID: 3, Label: "cota", Status: "auto_disabled", DisabledReason: ptrS("quota_exceeded")},
		},
		Providers: map[int64]string{3: "zai"},
		KeyUsage:  map[int64]postgres.KeyUsageRow{},
		PlanUsage: map[int64]keyPlanUsage{},
	}
	for i := range content.Keys {
		content.Keys[i].Return = newKeyReturnView(content.Keys[i], nil, false)
		content.Keys[i].Return.NoPlan = content.Keys[i].NoPlan
	}
	data := pageData{
		Title: "Chaves", ActiveNav: "keys", CSRFToken: "csrf",
		User:    &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin"},
		Content: content,
	}
	var out strings.Builder
	if err := r.pages["pages/keys.html"].ExecuteTemplate(&out, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys failed: %v", err)
	}
	html := out.String()
	for _, want := range []string{
		`class="o-stack u-my-6 c-keys-page"`,
		`type="checkbox" id="show-unavailable"`,
		`Mostrar indisponíveis (<span id="unavailable-count">2</span>)`,
		`<table class="c-key-table__table">`,
		`<th scope="col">Chave</th>`,
		`<th scope="col">Estado</th>`,
		`<th scope="col">Uso (7d)</th>`,
		`<th scope="col">5h</th>`,
		`<th scope="col">Semanal</th>`,
		`<th scope="col">Mensal</th>`,
		`<th scope="col">Ações</th>`,
		`document.addEventListener('htmx:oobAfterSwap'`,
		`returnElement.matches('.c-key-row__status[data-status][data-no-plan]')`,
		`returnElement.dataset.noPlan === 'true'`,
		`row.dataset.unavailable = String(status === 'manual_disabled' || (status === 'auto_disabled' && noPlan))`,
		`document.querySelectorAll('.c-key-row[data-unavailable="true"]').length`,
		`countElement.textContent = String(count)`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("estrutura da tabela sem %q", want)
		}
	}
	for _, id := range []int64{2, 3} {
		row := keyRowHTML(t, html, id)
		for _, want := range []string{`data-unavailable="true"`} {
			if !strings.Contains(row, want) {
				t.Errorf("linha indisponível %d sem %q", id, want)
			}
		}
	}
	for _, id := range []int64{1, 4} {
		row := keyRowHTML(t, html, id)
		if !strings.Contains(row, `data-unavailable="false"`) || strings.Contains(row, `x-show="showUnavailable"`) {
			t.Errorf("linha %d deveria permanecer visível por padrão: %s", id, row)
		}
	}
	for id := int64(1); id <= 4; id++ {
		row := keyRowHTML(t, html, id)
		for _, want := range []string{
			`x-data="{ open: false }"`,
			`@click.outside="open = false"`,
			`@keydown.escape="open = false; $refs.trigger.focus()"`,
			`:aria-expanded="open"`,
			fmt.Sprintf(`aria-controls="key-actions-%d"`, id),
			`$refs.menu.querySelector('button').focus()`,
			`c-key-actions__item--danger`,
			fmt.Sprintf(`id="key-quota-loader-%d"`, id),
			fmt.Sprintf(`id="key-quota-%d-5h"`, id),
			fmt.Sprintf(`id="key-quota-%d-weekly"`, id),
			fmt.Sprintf(`id="key-quota-%d-monthly"`, id),
			fmt.Sprintf(`id="key-quota-actions-%d"`, id),
			fmt.Sprintf(`id="key-return-%d"`, id),
			fmt.Sprintf(`data-status="%s"`, content.Keys[id-1].Status),
			fmt.Sprintf(`data-no-plan="%t"`, content.Keys[id-1].NoPlan),
		} {
			if !strings.Contains(row, want) {
				t.Errorf("linha %d sem %q", id, want)
			}
		}
		for _, forbidden := range []string{`aria-haspopup="menu"`, `role="menu"`, `role="menuitem"`} {
			if strings.Contains(row, forbidden) {
				t.Errorf("disclosure da linha %d não deveria usar semântica ARIA de menu: %s", id, forbidden)
			}
		}
		if strings.Contains(row, "c-button--warning") {
			t.Errorf("reativação da linha %d não deveria usar botão âmbar", id)
		}
	}
}

// keyRowHTML devolve o HTML da linha de uma chave: da âncora id="key-row-<id>"
// até o início da próxima linha ou, na última, do primeiro modal.
func keyRowHTML(t *testing.T, out string, keyID int64) string {
	t.Helper()
	marker := fmt.Sprintf(`id="key-row-%d"`, keyID)
	start := strings.Index(out, marker)
	if start < 0 {
		t.Fatalf("cartão da chave %d ausente no HTML", keyID)
	}
	rest := out[start+len(marker):]
	// O marcador do próximo cartão é `id="key-row-<id>"`: casa pelo prefixo
	// sem a fecha, senão o ID nunca casa e o cartão vira a página inteira.
	end := strings.Index(rest, `id="key-row-`)
	if i := strings.Index(rest, `<div class="c-modal"`); i >= 0 && (end < 0 || i < end) {
		end = i
	}
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

func ptrT(t time.Time) *time.Time { return &t }
