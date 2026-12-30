package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
	webassets "github.com/hacklabr/ai-pool/web"
)

// =============================================================================
// Testes do trecho "cota no provedor" (RF-14): GET /web/admin/keys/{id}/quota.
// =============================================================================

// fakeKeyQuotaService stub da porta KeyQuotaService.
type fakeKeyQuotaService struct {
	snap  domain.QuotaSnapshot
	err   error
	calls int
	orgID domain.OrganizationID
	keyID domain.ID
	force bool
}

func (f *fakeKeyQuotaService) GetKeyQuota(_ context.Context, orgID domain.OrganizationID, keyID domain.ID, force bool) (domain.QuotaSnapshot, error) {
	f.calls++
	f.orgID, f.keyID, f.force = orgID, keyID, force
	return f.snap, f.err
}

// newKeyQuotaTestAppInstance monta um App com templates reais (embed.FS),
// sessão de admin (ou outra role) e o serviço de cota injetado.
func newKeyQuotaTestAppInstance(t *testing.T, role domain.Role, svc KeyQuotaService) *App {
	t.Helper()
	store := &mockSessionStore{sess: &domain.Session{
		ID: "sess-quota", UserID: 1, OrgID: 1, Username: "admin",
		Role: role, CSRFToken: "csrf-test",
	}}
	a := NewApp(nil, store, nil, true, "")
	renderer, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer: %v", err)
	}
	a.SetTemplates(renderer)
	if svc != nil {
		a.SetKeyQuotaService(svc)
	}
	return a
}

func newKeyQuotaTestApp(t *testing.T, role domain.Role, svc KeyQuotaService) http.Handler {
	t.Helper()
	return newKeyQuotaTestAppInstance(t, role, svc).Handler()
}

func newAdminGetRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-quota"})
	return req
}

func ptrF(v float64) *float64 { return &v }

// sampleSnapshot é uma fotografia com três janelas, plano e leitura.
func sampleSnapshot() domain.QuotaSnapshot {
	reset5h := time.Date(2026, 12, 14, 15, 0, 0, 0, time.Local)
	resetWeek := time.Date(2026, 12, 20, 3, 0, 0, 0, time.Local)
	used, total := 1200000.0, 5000000.0
	return domain.QuotaSnapshot{
		KeyID: 7, ProviderID: 3, Source: "zai", PlanLabel: "GLM Coding Lite",
		ReadAt: time.Date(2026, 12, 14, 10, 5, 0, 0, time.Local),
		Windows: []domain.QuotaWindow{
			{Kind: domain.QuotaWindow5h, Label: "5h", UsedPct: ptrF(42.5), ResetAt: &reset5h, Unit: "tokens", Used: &used, Total: &total},
			{Kind: domain.QuotaWindowWeekly, Label: "semanal", UsedPct: ptrF(100), ResetAt: &resetWeek},
			{Kind: domain.QuotaWindowMonthly, Label: "mensal", UsedPct: ptrF(7)},
			{Kind: domain.QuotaWindowOther, Label: "MCP Tools", ResetAt: nil},
		},
	}
}

// TestKeyQuotaRoute_Sucesso valida uma leitura e os quatro alvos OOB: três
// percentuais fixos e ações. Detalhes antigos não concorrem com as células.
func TestKeyQuotaRoute_Sucesso(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: sampleSnapshot()}
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, svc)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if svc.calls != 1 || svc.keyID != 7 || svc.orgID != 1 || svc.force {
		t.Errorf("serviço chamado com calls=%d key=%d org=%d force=%v; want 1, 7, 1, false", svc.calls, svc.keyID, svc.orgID, svc.force)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="key-quota-7-5h"`, `id="key-quota-7-weekly"`, `id="key-quota-7-monthly"`,
		`id="key-quota-actions-7"`, `hx-swap-oob="true"`,
		`c-quota-cell c-quota-cell--normal`, `aria-label="Cota 5h usada" tabindex="0" aria-describedby="key-quota-reset-7-5h">42.5%</span>`,
		`aria-valuenow="42.5"`, `aria-valuetext="42.5%"`,
		`c-quota-cell c-quota-cell--critical`, `aria-label="Cota Semanal usada" tabindex="0" aria-describedby="key-quota-reset-7-weekly">100%</span>`,
		`class="c-quota-cell__reset"`, "renova", "03:00",
		`aria-label="Cota Mensal usada">7%</span>`,
		`GLM Coding Lite`, `lido 10:05`, `Ler cota novamente`,
		`hx-get="/web/admin/keys/7/quota?refresh=1"`, `hx-swap="none"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fragmento sem %q; body=%s", want, body)
		}
	}
	for _, id := range []string{"key-quota-7-5h", "key-quota-7-weekly", "key-quota-7-monthly", "key-quota-actions-7"} {
		if got := strings.Count(body, `id="`+id+`"`); got != 1 {
			t.Errorf("id %s apareceu %d vezes, want 1", id, got)
		}
	}
	for _, forbidden := range []string{"MCP Tools", "c-quota__meter", "c-quota__bar", "1.200.000 / 5.000.000", "🎁", "↻", "ZgotmplZ"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("fragmento não deveria conter %q: %s", forbidden, body)
		}
	}
	if got := strings.Count(body, `role="meter"`); got != 3 {
		t.Errorf("meters = %d, want 3", got)
	}
	if strings.Contains(body, "<!doctype html>") || strings.Contains(body, "<html") {
		t.Error("resposta deveria ser um fragmento sem layout")
	}
}

// TestKeyQuotaRoute_Formatacao valida os formatos numéricos do view-model.
func TestKeyQuotaRoute_Formatacao(t *testing.T) {
	reset := time.Now().Add(time.Hour)
	vm := newKeyQuotaView(9, domain.QuotaSnapshot{
		Windows: []domain.QuotaWindow{
			{Kind: domain.QuotaWindow5h, Label: "5h", UsedPct: ptrF(42), Used: ptrF(1200000), Total: ptrF(5000000), Unit: "tokens", ResetAt: &reset},
			{Kind: domain.QuotaWindowWeekly, Label: "semanal", UsedPct: ptrF(0.5), Used: ptrF(1234.5), Total: ptrF(9000)},
			{Kind: domain.QuotaWindowMonthly, Label: "mensal"},
		},
	})
	if len(vm.Cells) != 3 {
		t.Fatalf("células = %d, want 3", len(vm.Cells))
	}
	w0, w1, w2 := vm.Cells[0].Window, vm.Cells[1].Window, vm.Cells[2].Window
	if w0 == nil || w0.UsedText != "42" || w0.DetailText != "1.200.000 / 5.000.000 tokens" {
		t.Errorf("janela 0 = %+v", w0)
	}
	if w1 == nil || w1.UsedText != "0.5" || w1.DetailText != "1234.5 / 9.000" {
		t.Errorf("janela 1 = %+v", w1)
	}
	if w2 == nil || w2.UsedText != "" || w2.DetailText != "" || w2.HasPct {
		t.Errorf("janela sem valores deveria ter textos vazios: %+v", w2)
	}
	if vm.ErrorText != "" {
		t.Errorf("ErrorText = %q, want vazio", vm.ErrorText)
	}
}

// TestNewKeyQuotaView_Faixas: limites das faixas visuais (70 e 95), selo
// "esgotada" a partir de 100, arredondamento a uma casa (o número arredondado
// define a faixa — nunca "70%" em verde) e largura da barra limitada a 100%.
func TestNewKeyQuotaView_Faixas(t *testing.T) {
	cases := []struct {
		pct       float64
		wantText  string
		wantBand  string
		exhausted bool
		wantBar   string
	}{
		{0, "0", quotaBandNormal, false, "0"},
		{69.9, "69.9", quotaBandNormal, false, "69.9"},
		{70, "70", quotaBandAttention, false, "70"},
		{84.9, "84.9", quotaBandAttention, false, "84.9"},
		{85, "85", quotaBandHigh, false, "85"},
		{94.9, "94.9", quotaBandHigh, false, "94.9"},
		{95, "95", quotaBandCritical, false, "95"},
		{99.9, "99.9", quotaBandCritical, false, "99.9"},
		{100, "100", quotaBandCritical, true, "100"},
		{105, "105", quotaBandCritical, true, "100"},
		{105.5, "105.5", quotaBandCritical, true, "100"},
		{42.49713, "42.5", quotaBandNormal, false, "42.5"},
		{69.96, "70", quotaBandAttention, false, "70"},
		{99.96, "100", quotaBandCritical, true, "100"},
	}
	for _, c := range cases {
		t.Run(c.wantText, func(t *testing.T) {
			w := newKeyQuotaWindowView(domain.QuotaWindow{Label: "5h", UsedPct: ptrF(c.pct)})
			if !w.HasPct {
				t.Fatalf("pct %v: HasPct = false, want true", c.pct)
			}
			if w.UsedText != c.wantText || w.Band != c.wantBand || w.Exhausted != c.exhausted || w.BarPct != c.wantBar {
				t.Errorf("pct %v → texto %q faixa %q esgotada %v barra %q; want %q %q %v %q",
					c.pct, w.UsedText, w.Band, w.Exhausted, w.BarPct, c.wantText, c.wantBand, c.exhausted, c.wantBar)
			}
		})
	}
	// UsedPct (numérico) é o valor arredondado a uma casa.
	if w := newKeyQuotaWindowView(domain.QuotaWindow{UsedPct: ptrF(42.49713)}); w.UsedPct != 42.5 {
		t.Errorf("UsedPct = %v, want 42.5", w.UsedPct)
	}
}

// TestNewKeyQuotaView_SemPercentualEMCP: janela conhecida sem percentual fica
// vazia (nunca zero); MCP/outras janelas não entram no view-model renderizado.
func TestNewKeyQuotaView_SemPercentualEMCP(t *testing.T) {
	vm := newKeyQuotaView(7, domain.QuotaSnapshot{Windows: []domain.QuotaWindow{
		{Kind: domain.QuotaWindowMonthly, Label: "mensal"},
		{Kind: domain.QuotaWindowOther, Label: "MCP Tools", UsedPct: ptrF(99)},
	}})
	if len(vm.Cells) != 3 || vm.Cells[0].Window != nil || vm.Cells[1].Window != nil {
		t.Fatalf("células fixas/janelas filtradas inesperadas: %+v", vm.Cells)
	}
	w := vm.Cells[2].Window
	if w == nil || w.HasPct || w.UsedText != "" || w.Band != "" || w.BarPct != "" || w.Exhausted {
		t.Errorf("janela sem percentual deveria ficar vazia: %+v", w)
	}
	for _, cell := range vm.Cells {
		if cell.Window != nil && cell.Window.Label == "MCP Tools" {
			t.Errorf("MCP chegou ao view-model: %+v", cell)
		}
	}
	onlyMCP := newKeyQuotaView(7, domain.QuotaSnapshot{Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindowOther, Label: "MCP Tools"}}})
	if onlyMCP.ErrorText == "" {
		t.Error("fotografia só com MCP deveria informar ausência de janelas úteis")
	}
}

// TestNewKeyQuotaView_SemLeitura: fotografia sem ReadAt não exibe "lido 00:00".
func TestNewKeyQuotaView_SemLeitura(t *testing.T) {
	vm := newKeyQuotaView(7, domain.QuotaSnapshot{Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindow5h, Label: "5h", UsedPct: ptrF(1)}}})
	if vm.ReadAtText != "" {
		t.Errorf("ReadAtText = %q, want vazio sem ReadAt", vm.ReadAtText)
	}
}

// TestKeyQuotaErrorTone: um tom por classe de erro — "warning" pede ação,
// "muted" é só informativo, "" é neutro.
func TestKeyQuotaErrorTone(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"não suportado", &domain.QuotaError{Kind: domain.QuotaErrNotSupported}, "muted"},
		{"autenticação", &domain.QuotaError{Kind: domain.QuotaErrAuthFailed}, "warning"},
		{"provedor", &domain.QuotaError{Kind: domain.QuotaErrProvider}, "warning"},
		{"resposta não reconhecida", &domain.QuotaError{Kind: domain.QuotaErrMalformed}, ""},
		{"rede", &domain.QuotaError{Kind: domain.QuotaErrNetwork}, ""},
		{"chave inexistente", postgres.ErrNotFound, ""},
		{"erro de infra", errors.New("quota: decrypt key: kek antiga"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := newKeyQuotaErrorView(7, c.err); got.ErrorTone != c.want || got.ErrorText == "" || got.KeyID != 7 {
				t.Errorf("view = tone %q text %q key %d; want tone %q com texto e key 7", got.ErrorTone, got.ErrorText, got.KeyID, c.want)
			}
		})
	}
}

// TestKeyQuotaRoute_SemJanelas: fotografia sem janela vira texto, não linha vazia.
func TestKeyQuotaRoute_SemJanelas(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: domain.QuotaSnapshot{KeyID: 7}}
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, svc)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "não informou janelas de cota") {
		t.Errorf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestKeyQuotaRoute_Refresh: ?refresh=1 vira force=true no serviço.
func TestKeyQuotaRoute_Refresh(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: sampleSnapshot()}
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, svc)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota?refresh=1"))
	if rec.Code != http.StatusOK || !svc.force {
		t.Errorf("status=%d force=%v, want 200 e force=true", rec.Code, svc.force)
	}
	// Outros valores não forçam.
	svc.force = true
	h.ServeHTTP(httptest.NewRecorder(), newAdminGetRequest("/web/admin/keys/7/quota?refresh=yes"))
	if svc.force {
		t.Error("refresh=yes não deveria forçar")
	}
}

// TestKeyQuotaRoute_Erros: uma mensagem PT-BR por classe de erro — nunca 0% —
// cada uma com o seu tom visual no bloco (warning / muted / neutro).
func TestKeyQuotaRoute_Erros(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		want     string
		wantTone string // "" = neutro (sem modifier)
	}{
		{"não suportado", &domain.QuotaError{Kind: domain.QuotaErrNotSupported}, "sem leitura de cota para este provedor", "muted"},
		{"autenticação", &domain.QuotaError{Kind: domain.QuotaErrAuthFailed, Status: 401, Msg: "Invalid Authentication"}, "autenticação recusada pelo provedor", "warning"},
		{"provedor", &domain.QuotaError{Kind: domain.QuotaErrProvider, Status: 503}, "provedor indisponível", "warning"},
		{"provedor sem mensagem com status 200", &domain.QuotaError{Kind: domain.QuotaErrProvider, Status: 200}, "provedor indisponível", "warning"},
		{"provedor com mensagem: sem plano (Z.ai real, já mapeada pelo leitor)", &domain.QuotaError{Kind: domain.QuotaErrProvider, Status: 200, Msg: "conta sem plano de código no provedor"}, "erro do provedor: conta sem plano de código no provedor", "warning"},
		{"provedor com mensagem: payload vazio (Kimi real)", &domain.QuotaError{Kind: domain.QuotaErrProvider, Status: 200, Msg: "resposta vazia do provedor (conta sem plano de código?)"}, "erro do provedor: resposta vazia do provedor (conta sem plano de código?)", "warning"},
		{"provedor com mensagem bruta do provedor", &domain.QuotaError{Kind: domain.QuotaErrProvider, Status: 200, Msg: "Service Unavailable"}, "erro do provedor: Service Unavailable", "warning"},
		{"provedor com mensagem longa é truncada em 80", &domain.QuotaError{Kind: domain.QuotaErrProvider, Msg: strings.Repeat("x", 100)}, "erro do provedor: " + strings.Repeat("x", 80) + "…", "warning"},
		{"provedor com mensagem multibyte truncada por runa", &domain.QuotaError{Kind: domain.QuotaErrProvider, Msg: strings.Repeat("错", 100)}, "erro do provedor: " + strings.Repeat("错", 80) + "…", "warning"},
		{"provedor com mensagem de 80 runas inteiras", &domain.QuotaError{Kind: domain.QuotaErrProvider, Msg: strings.Repeat("y", 80)}, "erro do provedor: " + strings.Repeat("y", 80) + "<", "warning"},
		{"resposta não reconhecida", &domain.QuotaError{Kind: domain.QuotaErrMalformed}, "resposta do provedor não reconhecida", ""},
		{"rede", &domain.QuotaError{Kind: domain.QuotaErrNetwork}, "falha de rede", ""},
		{"sem plano de código ativo (#60)", &domain.QuotaError{Kind: domain.QuotaErrNoPlan, Source: "zai", Status: 200, Msg: "conta sem plano de código no provedor"}, "sem plano de código ativo no provedor", ""},
		{"chave inexistente", fmt.Errorf("quota: load key: %w", postgres.ErrNotFound), "chave não encontrada", ""},
		{"erro de infra", errors.New("quota: decrypt key: kek antiga"), "não foi possível ler a cota", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := &fakeKeyQuotaService{err: c.err}
			h := newKeyQuotaTestApp(t, domain.RoleAdmin, svc)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (erro dentro do fragmento); body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			wantText := strings.TrimSuffix(c.want, "<")
			for _, want := range []string{`c-quota-cell--error`, `c-key-actions__quota-error`, `title="` + wantText + `"`, `aria-label="` + wantText + `"`} {
				if !strings.Contains(body, want) {
					t.Errorf("fragmento deveria conter %q; body=%s", want, body)
				}
			}
			if c.wantTone != "" && !strings.Contains(body, `data-tone="`+c.wantTone+`"`) {
				t.Errorf("erro sem tom %q: %s", c.wantTone, body)
			}
			if got := strings.Count(body, `>—</span>`); got != 3 {
				t.Errorf("células de erro com traço = %d, want 3", got)
			}
			if strings.Contains(body, "0%") || strings.Contains(body, "lido ") {
				t.Errorf("erro não deveria exibir percentual zero nem horário; body=%s", body)
			}
			// Provedor sem leitura é só informativo: sem o ⚠ e em tom atenuado.
			if c.wantTone == "muted" && strings.Contains(body, "⚠") {
				t.Errorf("erro 'muted' não deveria levar ⚠; body=%s", body)
			}
			// Msg só vai para a tela no erro do provedor (sanitizada, sem a
			// chave); nos demais erros, nunca — nem texto interno de infra.
			if strings.Contains(body, "Invalid Authentication") || strings.Contains(body, "kek antiga") || strings.Contains(body, "\uFFFD") {
				t.Errorf("mensagem interna/exposta no fragmento: %s", body)
			}
			// Botão de tentar de novo continua disponível.
			if !strings.Contains(body, `hx-get="/web/admin/keys/7/quota?refresh=1"`) {
				t.Errorf("fragmento de erro deveria manter o botão atualizar; body=%s", body)
			}
		})
	}
}

// TestKeyQuotaRoute_SemServico: sem o serviço injetado, o trecho diz que a
// leitura não está configurada (degradação graceful, não 503).
func TestKeyQuotaRoute_SemServico(t *testing.T) {
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "leitura de cota não configurada") {
		t.Errorf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestKeyQuotaRoute_IdInvalido: id não numérico ou não positivo → texto, sem
// chamar o serviço.
func TestKeyQuotaRoute_IdInvalido(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: sampleSnapshot()}
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, svc)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/abc/quota"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "chave inválida") || svc.calls != 0 {
		t.Errorf("status=%d calls=%d body=%s", rec.Code, svc.calls, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "hx-get") {
		t.Error("id inválido não deveria gerar botão de atualizar")
	}
}

// TestKeyQuotaRoute_SemTemplates: sem renderer, 503 graceful.
func TestKeyQuotaRoute_SemTemplates(t *testing.T) {
	store := &mockSessionStore{sess: &domain.Session{
		ID: "sess-quota", UserID: 1, OrgID: 1, Username: "admin", Role: domain.RoleAdmin, CSRFToken: "c",
	}}
	a := NewApp(nil, store, nil, true, "")
	a.SetKeyQuotaService(&fakeKeyQuotaService{snap: sampleSnapshot()})

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

// TestKeyQuotaRoute_RequerAdminRole: user comum recebe 403 (middleware).
func TestKeyQuotaRoute_RequerAdminRole(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: sampleSnapshot()}
	h := newKeyQuotaTestApp(t, domain.RoleUser, svc)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
	if rec.Code != http.StatusForbidden || svc.calls != 0 {
		t.Errorf("status = %d calls=%d, want 403 e serviço intocado", rec.Code, svc.calls)
	}
}

// TestKeyQuotaRoute_RequerSessao: sem cookie, 401 (middleware).
func TestKeyQuotaRoute_RequerSessao(t *testing.T) {
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, &fakeKeyQuotaService{snap: sampleSnapshot()})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/web/admin/keys/7/quota", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// TestKeyQuotaRoute_SoGET: mutações não estão registradas nesta rota (405).
func TestKeyQuotaRoute_SoGET(t *testing.T) {
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, &fakeKeyQuotaService{snap: sampleSnapshot()})
	req := httptest.NewRequest(http.MethodPost, "/web/admin/keys/7/quota", nil)
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-quota"})
	req.AddCookie(&http.Cookie{Name: "aipp_csrf", Value: "csrf-test"})
	req.Header.Set("X-CSRF-Token", "csrf-test")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

// TestTemplateRenderer_RenderKeyQuotaPartial renderiza com o mesmo preparo do
// handler e confirma OOB, células fixas, ausência de plano e erros acessíveis.
func TestTemplateRenderer_RenderKeyQuotaPartial(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	render := func(vm keyQuotaView) string {
		t.Helper()
		prepareKeyQuotaOOB(&vm)
		rec := httptest.NewRecorder()
		if err := r.renderPartial(rec, "partials/key_quota.html", vm); err != nil {
			t.Fatalf("renderPartial: %v", err)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
		return rec.Body.String()
	}

	body := render(newKeyQuotaView(7, sampleSnapshot()))
	for _, want := range []string{"GLM Coding Lite", "lido 10:05", `c-quota-cell--normal`, `c-quota-cell--critical`, `hx-swap-oob="true"`, "Ler cota novamente"} {
		if !strings.Contains(body, want) {
			t.Errorf("partial sem %q", want)
		}
	}
	for _, forbidden := range []string{"<html", "MCP Tools", "c-quota__bar", "c-quota__meter"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("partial não deveria conter %q", forbidden)
		}
	}

	withoutPlan := render(newKeyQuotaView(7, domain.QuotaSnapshot{Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindow5h, Label: "5h", UsedPct: ptrF(1)}}}))
	if strings.Contains(withoutPlan, "GLM Coding Lite") || strings.Count(withoutPlan, `id="key-quota-7-`) != 3 {
		t.Errorf("partial sem plano/células fixas inesperado: %q", withoutPlan)
	}

	for _, tone := range []string{"warning", "muted", ""} {
		body = render(keyQuotaView{ErrorText: "falha de rede", ErrorTone: tone})
		if strings.Count(body, `title="falha de rede"`) != 3 || strings.Count(body, `>—</span>`) != 3 || strings.Contains(body, "0%") {
			t.Errorf("erro (tom %q) sem três células acessíveis: %s", tone, body)
		}
		if strings.Contains(body, "hx-get") {
			t.Error("erro sem KeyID não deveria ter botão")
		}
	}

	if err := r.renderPartial(httptest.NewRecorder(), "partials/nao-existe.html", nil); err == nil {
		t.Error("partial inexistente deveria dar erro")
	}
}

// TestTemplateRenderer_RenderKeyQuotaResetPopover cobre a associação acessível,
// o conteúdo temporal e a substituição OOB do popover junto com cada célula.
func TestTemplateRenderer_RenderKeyQuotaResetPopover(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	renderCell := func(cell keyQuotaCellView) string {
		t.Helper()
		rec := httptest.NewRecorder()
		if err := r.renderPartial(rec, "partials/key_quota_cell.html", cell); err != nil {
			t.Fatalf("renderPartial: %v", err)
		}
		return rec.Body.String()
	}

	t.Run("futuro acessível", func(t *testing.T) {
		reset := time.Now().Add(8 * time.Hour)
		body := renderCell(keyQuotaCellView{
			KeyID: 42, Kind: domain.QuotaWindowWeekly, Label: "Semanal",
			Window: &keyQuotaWindowView{HasPct: true, UsedText: "97", BarPct: "97", ResetAt: &reset},
		})
		for _, want := range []string{
			`role="meter"`, `tabindex="0"`, `aria-describedby="key-quota-reset-42-weekly"`,
			`id="key-quota-reset-42-weekly" role="tooltip"`,
			`Renovação da cota semanal`, `>` + reset.Local().Format("02/01/2006 15:04") + `</time>`,
			`datetime="` + reset.UTC().Format("2006-01-02T15:04:05Z") + `"`,
			`class="c-quota-cell__popover-relative">em `,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("popover sem %q: %s", want, body)
			}
		}
	})

	t.Run("sem reset ou percentual não cria controle", func(t *testing.T) {
		reset := time.Now().Add(time.Hour)
		for _, window := range []*keyQuotaWindowView{
			{HasPct: true, UsedText: "7", BarPct: "7"},
			{HasPct: false, ResetAt: &reset},
		} {
			body := renderCell(keyQuotaCellView{KeyID: 42, Kind: domain.QuotaWindowMonthly, Label: "Mensal", Window: window})
			for _, forbidden := range []string{`tabindex=`, `aria-describedby=`, `role="tooltip"`, `key-quota-reset-42-monthly`} {
				if strings.Contains(body, forbidden) {
					t.Errorf("célula sem popover deveria omitir %q: %s", forbidden, body)
				}
			}
		}
	})

	t.Run("esgotada vencida mantém data inline", func(t *testing.T) {
		reset := time.Now().Add(-time.Hour)
		body := renderCell(keyQuotaCellView{
			KeyID: 42, Kind: domain.QuotaWindowWeekly, Label: "Semanal",
			Window: &keyQuotaWindowView{HasPct: true, UsedText: "100", BarPct: "100", Exhausted: true, ResetAt: &reset},
		})
		for _, want := range []string{
			`class="c-quota-cell__reset"`, `renova ` + reset.Local().Format("02/01/2006 15:04"),
			`role="tooltip"`, `class="c-quota-cell__popover-relative">renovação pendente</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("esgotada sem %q: %s", want, body)
			}
		}
	})

	t.Run("OOB mantém IDs únicos por chave e janela", func(t *testing.T) {
		vm := newKeyQuotaView(7, sampleSnapshot())
		prepareKeyQuotaOOB(&vm)
		rec := httptest.NewRecorder()
		if err := r.renderPartial(rec, "partials/key_quota.html", vm); err != nil {
			t.Fatalf("renderPartial: %v", err)
		}
		body := rec.Body.String()
		if got := strings.Count(body, `role="tooltip"`); got != 2 {
			t.Errorf("tooltips = %d, want 2 (mensal não tem ResetAt)", got)
		}
		for _, id := range []string{
			"key-quota-7-5h", "key-quota-7-weekly", "key-quota-7-monthly",
			"key-quota-reset-7-5h", "key-quota-reset-7-weekly", "key-quota-actions-7",
		} {
			if got := strings.Count(body, `id="`+id+`"`); got != 1 {
				t.Errorf("id %s apareceu %d vezes, want 1", id, got)
			}
		}
		if strings.Contains(body, `id="key-quota-reset-7-monthly"`) {
			t.Error("mensal sem ResetAt não deveria ter tooltip")
		}
	})
}

// TestTemplateRenderer_RenderKeys_QuotaHook valida que a página de chaves tem
// um contêiner por chave apontando para a rota de cota — com o bloco de carga
// "lendo cota…" dentro —, depois do bloco de uso estimado (que continua
// intacto), e a nova grade do cartão: cabeçalho, status + retorno em destaque,
// meta, cota e rodapé (motivo + ações).
func TestTemplateRenderer_RenderKeys_QuotaHook(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	sess := &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin", CSRFToken: "csrf"}
	until := time.Now().Add(time.Hour) // futuro: "↻ volta em 60 min"
	content := keysContent{
		Keys: []keyListItem{
			{ID: 5, ProviderID: 3, Label: "principal", Status: "enabled", PlanName: ptrS("Lite"), PlanRenewalDate: ptrS("2026-12-20")},
			{ID: 6, ProviderID: 3, Label: "secundária", Status: "auto_disabled", DisabledUntil: &until,
				DisabledReason: ptrS("quota_exceeded"), ErrorCount: 3},
			{ID: 8, ProviderID: 3, Label: "terciária", Status: "auto_disabled"},
		},
		Providers: map[int64]string{3: "zai"},
		KeyUsage:  map[int64]postgres.KeyUsageRow{},
		// Chave 5 com plano configurado: o bloco de uso estimado renderiza.
		PlanUsage: map[int64]keyPlanUsage{5: {PlanConfigured: true}},
	}
	for i := range content.Keys {
		content.Keys[i].Return = newKeyReturnView(content.Keys[i], nil, false)
	}
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: sess, CSRFToken: "csrf", Content: content}

	var buf strings.Builder
	if err := r.pages["pages/keys.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		`id="key-quota-loader-5"`, `id="key-quota-loader-6"`,
		`hx-get="/web/admin/keys/5/quota" hx-trigger="load" hx-swap="none"`,
		`id="key-quota-5-5h"`, `id="key-quota-5-weekly"`, `id="key-quota-5-monthly"`,
		`id="key-quota-actions-5"`, `Ler cota novamente`,
		`aria-label="Lendo cota 5h"`, `aria-label="Lendo cota Semanal"`, `aria-label="Lendo cota Mensal"`,
		"uso do plano:", // bloco estimado preservado
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render keys: missing %q", want)
		}
	}
	if got := strings.Count(out, `class="c-key-row__quota-loader"`); got != len(content.Keys) {
		t.Errorf("loaders = %d, want um por chave (%d)", got, len(content.Keys))
	}
	if got := strings.Count(out, `hx-trigger="load"`); got != len(content.Keys) {
		t.Errorf("leituras iniciais = %d, want %d", got, len(content.Keys))
	}
	// A legenda compacta é recolhível e mantém badge e explicação agrupados.
	if !strings.Contains(out, `<details class="c-key-legend u-text-sm">`) {
		t.Error("legenda de estados sem o elemento details compacto")
	}
	if got := strings.Count(out, `class="c-key-legend__item"`); got != 4 {
		t.Errorf("legenda tem %d itens agrupados, want 4", got)
	}
	for _, want := range []string{
		`Ativa</span><span>no pool, candidata a LRU.</span>`,
		`Manual</span><span>admin desativou; só admin reativa.</span>`,
		`Auto-desativada</span><span>sistema desativou; reativa na data agendada — ou o admin desativa de vez.</span>`, // (#68)
		`Ocupada</span><span>no limite de requisições simultâneas do provedor;`,                                        // (#67)
	} {
		if !strings.Contains(out, want) {
			t.Errorf("legenda sem badge e texto agrupados: %q", want)
		}
	}

	// O contêiner de cota vem DEPOIS do bloco de uso estimado da mesma chave.
	planBlock := strings.Index(out, "uso do plano:")
	quotaHook := strings.Index(out, `id="key-quota-loader-5"`)
	if planBlock < 0 || quotaHook < planBlock {
		t.Errorf("contêiner de cota (%d) deveria vir depois do bloco de uso estimado (%d)", quotaHook, planBlock)
	}

	// "Testar todas" grava a flag antes do reload; a carga seguinte consome a
	// flag e força TODOS os fragmentos com ?refresh=1 via configRequest, sem
	// duplicar o hx-trigger="load". O botão avulso usa htmx.ajax no mesmo
	// endpoint, sem POST de teste e sem reload.
	for _, want := range []string{
		`sessionStorage.setItem('aipp.quota.refresh','1')`,
		`sessionStorage.removeItem(refreshFlag)`,
		`document.addEventListener('htmx:configRequest'`,
		`event.detail.path += '?refresh=1'`,
		`htmx.ajax('GET', container.getAttribute('hx-get') + '?refresh=1'`,
		`source: container`,
		`target: container`,
		`swap: 'none'`,
		`id="refresh-quotas"`,
		`trigger.setAttribute('aria-busy', 'true')`,
		`Promise.allSettled(requests)`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render keys: controle de atualização sem %q", want)
		}
	}
	flagAt := strings.Index(out, `sessionStorage.setItem('aipp.quota.refresh','1')`)
	if flagAt < 0 || !strings.Contains(out[flagAt:], "location.reload()") {
		t.Error("a flag de atualização deveria anteceder o reload do teste em lote")
	}
	refreshButton := out[strings.Index(out, `id="refresh-quotas"`):]
	refreshButton = refreshButton[:strings.Index(refreshButton, "</button>")]
	if strings.Contains(refreshButton, "hx-") || strings.Contains(refreshButton, "location.reload") {
		t.Errorf("botão Atualizar cotas não deveria testar chaves nem recarregar a página: %s", refreshButton)
	}

	// Falhas da API mostram error.message (ex.: 409 no_plan), com o texto HTTP
	// anterior como fallback para corpos sem esse envelope.
	for _, prefix := range []string{"Falha no teste em lote", "Falha no teste", "Falha ao reativar"} {
		want := "let m='" + prefix + " (HTTP '+s+')';try{const d=JSON.parse(event.detail.xhr.responseText);if(d.error&&d.error.message){m=d.error.message}}catch(e){}alert(m)"
		if !strings.Contains(out, want) {
			t.Errorf("handler %q sem error.message e fallback HTTP: %s", prefix, out)
		}
	}

	// Chave 6 (auto-desativada com data): retorno em destaque, no alto à
	// direita (dentro do bloco de status, antes da meta), com horário absoluto.
	row6 := out[strings.Index(out, `id="key-row-6"`):]
	row6 = row6[:strings.Index(row6, `id="key-row-8"`)]
	for _, want := range []string{
		`c-key-row__status`,
		`c-status-badge c-status-badge--warning">Auto-desativada</span>`,
		`<span class="c-key-row__return-in">↻ volta `,
		`<time class="c-key-row__return-at" datetime="` + until.UTC().Format("2006-01-02T15:04:05Z") + `">`,
		`>` + until.Local().Format("02/01/2006 15:04") + `</time>`,
		`motivo: cota do plano esgotada · 3 erros`,
		`c-key-row__state`,
		`c-key-row__actions`,
		`c-key-actions__menu`,
	} {
		if !strings.Contains(row6, want) {
			t.Errorf("cartão 6 sem %q; cartão=%s", want, row6)
		}
	}
	if i, j := strings.Index(row6, "c-key-row__return-in"), strings.Index(row6, "c-key-row__usage"); i < 0 || j < i {
		t.Errorf("linha de retorno deveria estar no estado, antes do uso: %s", row6)
	}
	state := row6[strings.Index(row6, `class="c-key-row__state"`):strings.Index(row6, `class="c-key-row__usage"`)]
	if !strings.Contains(state, "motivo: cota do plano esgotada · 3 erros") {
		t.Errorf("motivo deveria permanecer junto ao estado: %s", state)
	}
	// Data vencida: o texto não diz "volta vencido".
	content.Keys[1].DisabledUntil = ptrT(time.Now().Add(-time.Hour))
	content.Keys[1].Return = newKeyReturnView(content.Keys[1], nil, false)
	buf.Reset()
	if err := r.pages["pages/keys.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys failed: %v", err)
	}
	if !strings.Contains(buf.String(), "↻ reativação pendente") {
		t.Errorf("data vencida deveria mostrar 'reativação pendente': %s", buf.String())
	}

	// Chave 8 (auto-desativada sem data): mantém o aviso; sem linha de retorno.
	row8 := out[strings.Index(out, `id="key-row-8"`):]
	if !strings.Contains(row8, "⚠ sem data de reativação agendada") || strings.Contains(row8, "c-key-row__return") {
		t.Errorf("cartão 8 deveria manter só o aviso sem data: %s", row8)
	}
}

func ptrS(s string) *string { return &s }
