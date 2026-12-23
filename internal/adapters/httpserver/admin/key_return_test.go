package admin

import (
	"context"
	"encoding/json"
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

// fakeQuotaOutcomeView guarda só os desfechos necessários aos testes do admin.
type fakeQuotaOutcomeView map[domain.ID]domain.QuotaOutcome

func (f fakeQuotaOutcomeView) PutOutcome(keyID domain.ID, outcome domain.QuotaOutcome) {
	f[keyID] = outcome
}

func (f fakeQuotaOutcomeView) LastOutcome(keyID domain.ID) (domain.QuotaOutcome, bool) {
	outcome, ok := f[keyID]
	return outcome, ok
}

// fakeKeyReturnSource devolve a chave atual sem exigir PostgreSQL.
type fakeKeyReturnSource struct {
	key   *domain.ProviderKey
	err   error
	calls int
	orgID domain.OrganizationID
	keyID domain.ID
}

func (f *fakeKeyReturnSource) GetByID(_ context.Context, orgID domain.OrganizationID, keyID domain.ID) (*domain.ProviderKey, error) {
	f.calls++
	f.orgID, f.keyID = orgID, keyID
	return f.key, f.err
}

// TestKeysPageReturnViewModel_NoPlan prova que somente a última leitura
// no_plan liga a flag; sem a dependência opcional, nenhuma chave muda.
func TestKeysPageReturnViewModel_NoPlan(t *testing.T) {
	until := time.Now().Add(72 * time.Hour)
	outcomes := fakeQuotaOutcomeView{
		1: {Kind: domain.QuotaErrNoPlan, At: time.Now()},
		2: {Kind: domain.QuotaErrNetwork, At: time.Now()},
		3: {Kind: "", At: time.Now()},
		4: {Kind: domain.QuotaErrAuthFailed, At: time.Now()},
	}
	keys := []keyListItem{
		{ID: 1, Status: "auto_disabled", DisabledUntil: &until},
		{ID: 2, Status: "auto_disabled", DisabledUntil: &until},
		{ID: 3, Status: "auto_disabled", DisabledUntil: &until},
		{ID: 4, Status: "auto_disabled", DisabledUntil: &until},
		{ID: 5, Status: "auto_disabled", DisabledUntil: &until}, // ainda sem outcome
	}

	a := NewApp(nil, nil, nil, true, "")
	a.SetQuotaOutcomeView(outcomes)
	a.setKeyReturnViews(keys)
	for i := range keys {
		want := keys[i].ID == 1
		if keys[i].NoPlan != want || keys[i].Return.NoPlan != want {
			t.Errorf("chave %d: NoPlan item/view = %v/%v, want %v", keys[i].ID, keys[i].NoPlan, keys[i].Return.NoPlan, want)
		}
		if keys[i].Return.ID != keys[i].ID || keys[i].Return.DisabledUntil != &until {
			t.Errorf("chave %d: view de retorno perdeu estado persistido: %+v", keys[i].ID, keys[i].Return)
		}
	}

	withoutOutcomes := NewApp(nil, nil, nil, true, "")
	withoutOutcomes.setKeyReturnViews(keys)
	for _, key := range keys {
		if key.NoPlan || key.Return.NoPlan {
			t.Errorf("chave %d mudou sem QuotaOutcomeView", key.ID)
		}
	}
}

// TestKeyQuotaRoute_KeyReturnOOB valida o aviso sem data, a restauração da
// data numa leitura normal e a equivalência byte a byte com a área da página
// (descontado apenas o atributo hx-swap-oob, ausente na renderização inicial).
func TestKeyQuotaRoute_KeyReturnOOB(t *testing.T) {
	until := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	reason := domain.ReasonQuotaExceeded
	key := &domain.ProviderKey{
		ID: 7, OrgID: 1, ProviderID: 3, Label: "principal",
		Status: domain.KeyStatusAutoDisabled, DisabledReason: &reason, DisabledUntil: &until,
	}

	tests := []struct {
		name       string
		svc        *fakeKeyQuotaService
		outcome    *domain.QuotaOutcome
		wantNoPlan bool
	}{
		{"sem plano", &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNoPlan}}, &domain.QuotaOutcome{Kind: domain.QuotaErrNoPlan, At: time.Now()}, true},
		{"leitura normal", &fakeKeyQuotaService{snap: sampleSnapshot()}, &domain.QuotaOutcome{At: time.Now()}, false},
		{"outro erro mantém apresentação", &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNetwork}}, &domain.QuotaOutcome{Kind: domain.QuotaErrNetwork, At: time.Now()}, false},
		{"sem outcome mantém apresentação", &fakeKeyQuotaService{snap: sampleSnapshot()}, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outcomes := fakeQuotaOutcomeView{}
			if tc.outcome != nil {
				outcomes[domain.ID(key.ID)] = *tc.outcome
			}
			source := &fakeKeyReturnSource{key: key}
			a := newKeyQuotaTestAppInstance(t, domain.RoleAdmin, tc.svc)
			a.SetQuotaOutcomeView(outcomes)
			a.keyReturnRepo = source

			rec := httptest.NewRecorder()
			a.Handler().ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if source.calls != 1 || source.orgID != 1 || source.keyID != 7 {
				t.Fatalf("GetByID calls/org/key = %d/%d/%d, want 1/1/7", source.calls, source.orgID, source.keyID)
			}

			oob := extractKeyReturn(t, rec.Body.String(), key.ID)
			if !strings.Contains(oob, `hx-swap-oob="true"`) {
				t.Fatalf("área sem hx-swap-oob: %s", oob)
			}
			for _, want := range []string{`data-status="auto_disabled"`, fmt.Sprintf(`data-no-plan="%t"`, tc.wantNoPlan)} {
				if !strings.Contains(oob, want) {
					t.Errorf("OOB sem hook de sincronização %q: %s", want, oob)
				}
			}
			hasNotice := strings.Contains(oob, "⚠ sem plano de código ativo no provedor — sem reativação automática")
			if hasNotice != tc.wantNoPlan {
				t.Errorf("aviso no_plan = %v, want %v; área=%s", hasNotice, tc.wantNoPlan, oob)
			}
			hasDate := strings.Contains(oob, "c-key-row__return-at") && strings.Contains(oob, until.Local().Format("02/01/2006 15:04"))
			if hasDate == tc.wantNoPlan {
				t.Errorf("presença da data = %v com no_plan=%v; área=%s", hasDate, tc.wantNoPlan, oob)
			}
			if tc.wantNoPlan {
				for _, forbidden := range []string{"↻ volta", "↻ reativação pendente", "<time"} {
					if strings.Contains(oob, forbidden) {
						t.Errorf("área no_plan não deveria conter %q: %s", forbidden, oob)
					}
				}
				if !strings.Contains(oob, `class="c-key-row__return" role="status"`) {
					t.Errorf("aviso sem ênfase/acessibilidade: %s", oob)
				}
			}

			// Renderiza a página real com o MESMO construtor e compara a área.
			content := keysContent{
				Keys:      []keyListItem{keyListItemFromDomain(key)},
				Providers: map[int64]string{3: "zai"},
				KeyUsage:  map[int64]postgres.KeyUsageRow{},
				PlanUsage: map[int64]keyPlanUsage{},
			}
			a.setKeyReturnViews(content.Keys)
			data := pageData{Title: "Chaves", ActiveNav: "keys", User: &sessionContext{UserID: 1, OrgID: 1, Role: "admin"}, Content: content}
			var page strings.Builder
			if err := a.renderer.pages["pages/keys.html"].ExecuteTemplate(&page, "layouts/base.html", data); err != nil {
				t.Fatalf("render keys: %v", err)
			}
			pageArea := extractKeyReturn(t, page.String(), key.ID)
			oobWithoutSwap := strings.Replace(oob, ` hx-swap-oob="true"`, "", 1)
			if oobWithoutSwap != pageArea {
				t.Errorf("OOB difere da página:\nOOB:  %q\npage: %q", oobWithoutSwap, pageArea)
			}
		})
	}
}

// TestKeyQuotaRoute_SemOutcomeViewNaoEmiteOOB preserva o fragmento antigo
// quando a dependência opcional não foi injetada.
func TestKeyQuotaRoute_SemOutcomeViewNaoEmiteOOB(t *testing.T) {
	h := newKeyQuotaTestApp(t, domain.RoleAdmin, &fakeKeyQuotaService{snap: sampleSnapshot()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/7/quota"))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "key-return-") {
		t.Errorf("sem outcome view não deveria anexar retorno; status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `id="key-quota-7-5h"`) || !strings.Contains(rec.Body.String(), "hx-swap-oob") {
		t.Errorf("células e ações deveriam continuar OOB: %s", rec.Body.String())
	}
}

// extractKeyReturn recorta a área, que não contém outro div aninhado.
func extractKeyReturn(t *testing.T, html string, keyID domain.ID) string {
	t.Helper()
	marker := fmt.Sprintf(`<div class="c-key-row__status" id="key-return-%d"`, keyID)
	start := strings.Index(html, marker)
	if start < 0 {
		t.Fatalf("área key-return-%d ausente; HTML=%s", keyID, html)
	}
	rest := html[start:]
	end := strings.Index(rest, "</div>")
	if end < 0 {
		t.Fatalf("área key-return-%d sem fechamento; HTML=%s", keyID, rest)
	}
	return rest[:end+len("</div>")]
}

// -----------------------------------------------------------------------------
// Cota mensal da assinatura sem data de renovação do plano (#72): aviso no
// cartão, ao lado da data provisória.
// -----------------------------------------------------------------------------

// TestKeyMonthlyNoRenewal_Predicate: o aviso liga só com chave
// auto-desativada, dica = marcador do domínio e data de renovação vazia —
// qualquer outro status, dica ou data o deixa desligado.
func TestKeyMonthlyNoRenewal_Predicate(t *testing.T) {
	marker := domain.HintMonthlyNoRenewal
	other := "2026-12-20T00:00:00Z"
	date := "2026-01-20"
	cases := []struct {
		name     string
		status   string
		hint     *string
		renewal  *string
		wantFlag bool
	}{
		{"auto_disabled + marcador + sem data", "auto_disabled", &marker, nil, true},
		{"auto_disabled + marcador + com data", "auto_disabled", &marker, &date, false},
		{"auto_disabled + outra dica + sem data", "auto_disabled", &other, nil, false},
		{"auto_disabled + sem dica + sem data", "auto_disabled", nil, nil, false},
		{"enabled + marcador + sem data", "enabled", &marker, nil, false},
		{"manual_disabled + marcador + sem data", "manual_disabled", &marker, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := keyMonthlyNoRenewal(tc.status, tc.hint, tc.renewal); got != tc.wantFlag {
				t.Errorf("keyMonthlyNoRenewal = %v, want %v", got, tc.wantFlag)
			}
		})
	}
}

// TestKeysPageReturnViewModel_MonthlyNoRenewal: a flag nasce no DTO montado
// da entidade (keyListItemFromDomain) e chega ao view-model do partial
// (setKeyReturnViews) — e só nele: não vaza para o JSON da API.
func TestKeysPageReturnViewModel_MonthlyNoRenewal(t *testing.T) {
	until := time.Now().Add(time.Hour)
	marker := domain.HintMonthlyNoRenewal
	other := "2026-12-20T00:00:00Z"
	renewal := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	monthly := domain.ReasonQuotaMonthly
	keys := []keyListItem{
		keyListItemFromDomain(&domain.ProviderKey{ID: 1, Status: domain.KeyStatusAutoDisabled, DisabledUntil: &until, LastErrorHint: &marker}),
		keyListItemFromDomain(&domain.ProviderKey{ID: 2, Status: domain.KeyStatusAutoDisabled, DisabledUntil: &until, LastErrorHint: &marker, PlanRenewalDate: &renewal}),
		keyListItemFromDomain(&domain.ProviderKey{ID: 3, Status: domain.KeyStatusAutoDisabled, DisabledReason: &monthly, DisabledUntil: &until, LastErrorHint: &other, PlanRenewalDate: &renewal}),
		keyListItemFromDomain(&domain.ProviderKey{ID: 4, Status: domain.KeyStatusEnabled, LastErrorHint: &marker}),
	}
	want := []bool{true, false, false, false}
	for i := range keys {
		if keys[i].MonthlyNoRenewal != want[i] {
			t.Errorf("chave %d: MonthlyNoRenewal = %v, want %v", keys[i].ID, keys[i].MonthlyNoRenewal, want[i])
		}
	}

	a := NewApp(nil, nil, nil, true, "")
	a.setKeyReturnViews(keys)
	for i := range keys {
		if keys[i].Return.MonthlyNoRenewal != want[i] {
			t.Errorf("chave %d: view MonthlyNoRenewal = %v, want %v", keys[i].ID, keys[i].Return.MonthlyNoRenewal, want[i])
		}
		if keys[i].Return.ID != keys[i].ID {
			t.Errorf("chave %d: view perdeu o ID", keys[i].ID)
		}
	}

	// Campo somente da página: ausente do JSON da API de chaves.
	b, err := json.Marshal(keys[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "monthly_no_renewal") || strings.Contains(string(b), domain.HintMonthlyNoRenewal) {
		t.Errorf("JSON da API expôs o aviso/a dica: %s", b)
	}
}

// TestTemplateRenderer_Keys_MonthlyNoRenewalWarning: o aviso aparece uma única
// vez — na chave com a flag — embaixo da data provisória ("↻ volta"), que
// continua exibida; a chave quota_monthly com data mostra o rótulo novo e a
// data, sem aviso; a quota_exceeded comum fica como antes.
func TestTemplateRenderer_Keys_MonthlyNoRenewalWarning(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	sess := &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin", CSRFToken: "csrf"}
	until := time.Now().Add(time.Hour)
	renewal := "2026-01-20"
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: sess, CSRFToken: "csrf", Content: keysContent{
		Keys: []keyListItem{
			{ID: 1, ProviderID: 3, Label: "mensal sem data", Status: "auto_disabled", DisabledReason: ptrS("quota_exceeded"), DisabledUntil: &until, MonthlyNoRenewal: true},
			{ID: 2, ProviderID: 3, Label: "mensal com data", Status: "auto_disabled", DisabledReason: ptrS("quota_monthly"), DisabledUntil: ptrT(time.Now().Add(5 * 24 * time.Hour)), PlanRenewalDate: &renewal},
			{ID: 3, ProviderID: 3, Label: "cota comum", Status: "auto_disabled", DisabledReason: ptrS("quota_exceeded"), DisabledUntil: ptrT(time.Now().Add(30 * time.Minute))},
		},
		Providers: map[int64]string{3: "kimi"},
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
	const warning = "⚠ sem data de renovação do plano — não é possível calcular o retorno da cota mensal"
	if got := strings.Count(out, warning); got != 1 {
		t.Fatalf("aviso presente %d vez(es), want 1 (só a chave sem data)", got)
	}
	area := extractKeyReturn(t, out, 1)
	if !strings.Contains(area, warning) || !strings.Contains(area, "↻ volta") || !strings.Contains(area, `role="status"`) {
		t.Errorf("área da chave 1 deveria ter o aviso embaixo da data provisória: %s", area)
	}
	if strings.Index(area, "↻ volta") > strings.Index(area, warning) {
		t.Errorf("aviso deveria vir depois da data provisória: %s", area)
	}
	area = extractKeyReturn(t, out, 2)
	if strings.Contains(area, warning) {
		t.Errorf("chave quota_monthly com data não deveria ter o aviso: %s", area)
	}
	for _, want := range []string{"↻ volta", `class="c-key-row__return-at"`} {
		if !strings.Contains(area, want) {
			t.Errorf("chave quota_monthly com data deveria mostrar a data de retorno (%q): %s", want, area)
		}
	}
	if !strings.Contains(out, "motivo: cota mensal da assinatura esgotada<") {
		t.Error("render keys: missing rótulo do quota_monthly na linha motivo:")
	}
	area = extractKeyReturn(t, out, 3)
	if strings.Contains(area, warning) || !strings.Contains(area, "↻ volta") {
		t.Errorf("chave quota_exceeded comum deveria ficar como antes (data, sem aviso): %s", area)
	}
}

// TestKeyQuotaRoute_KeyReturnOOB_MonthlyNoRenewal: a substituição fora de banda
// (fragmento de cota) carrega o aviso e segue byte a byte igual à área da
// página — a flag vem do mesmo construtor nos dois caminhos.
func TestKeyQuotaRoute_KeyReturnOOB_MonthlyNoRenewal(t *testing.T) {
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	reason := domain.ReasonQuotaExceeded
	hint := domain.HintMonthlyNoRenewal
	key := &domain.ProviderKey{
		ID: 8, OrgID: 1, ProviderID: 3, Label: "kimi sem data",
		Status: domain.KeyStatusAutoDisabled, DisabledReason: &reason, DisabledUntil: &until, LastErrorHint: &hint,
	}
	outcomes := fakeQuotaOutcomeView{8: {At: time.Now()}}
	source := &fakeKeyReturnSource{key: key}
	a := newKeyQuotaTestAppInstance(t, domain.RoleAdmin, &fakeKeyQuotaService{snap: sampleSnapshot()})
	a.SetQuotaOutcomeView(outcomes)
	a.keyReturnRepo = source

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, newAdminGetRequest("/web/admin/keys/8/quota"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	oob := extractKeyReturn(t, rec.Body.String(), key.ID)
	if !strings.Contains(oob, `hx-swap-oob="true"`) {
		t.Fatalf("área sem hx-swap-oob: %s", oob)
	}
	const warning = "⚠ sem data de renovação do plano — não é possível calcular o retorno da cota mensal"
	if !strings.Contains(oob, warning) || !strings.Contains(oob, "↻ volta") {
		t.Errorf("OOB deveria levar o aviso e a data provisória: %s", oob)
	}

	content := keysContent{
		Keys:      []keyListItem{keyListItemFromDomain(key)},
		Providers: map[int64]string{3: "kimi"},
		KeyUsage:  map[int64]postgres.KeyUsageRow{},
		PlanUsage: map[int64]keyPlanUsage{},
	}
	a.setKeyReturnViews(content.Keys)
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: &sessionContext{UserID: 1, OrgID: 1, Role: "admin"}, Content: content}
	var page strings.Builder
	if err := a.renderer.pages["pages/keys.html"].ExecuteTemplate(&page, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys: %v", err)
	}
	pageArea := extractKeyReturn(t, page.String(), key.ID)
	oobWithoutSwap := strings.Replace(oob, ` hx-swap-oob="true"`, "", 1)
	if oobWithoutSwap != pageArea {
		t.Errorf("OOB difere da página:\nOOB:  %q\npage: %q", oobWithoutSwap, pageArea)
	}
	if !strings.Contains(pageArea, warning) {
		t.Errorf("página sem o aviso: %s", pageArea)
	}
}
