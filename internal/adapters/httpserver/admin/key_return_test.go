package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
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
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "key-return-") || strings.Contains(rec.Body.String(), "hx-swap-oob") {
		t.Errorf("sem outcome view a resposta deveria ser só cota; status=%d body=%s", rec.Code, rec.Body.String())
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
