package admin

import (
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

// =============================================================================
// Testes da ocupação das chaves no painel (RF-21, #67): o teto de espera por
// vaga no PATCH (API em ms, formulário em minutos), a lista com e sem a view
// de ocupação, e o cartão com o selo "ocupada" e o rodapé "N em curso · M na
// fila". Fakes para o repositório e a view — sem banco.
// =============================================================================

// fakeOccupancyView devolve a ocupação cadastrada por chave.
type fakeOccupancyView struct {
	inflight  map[domain.ID]int
	saturated map[domain.ID]bool
	waiters   map[domain.ID]int
}

func (v *fakeOccupancyView) Inflight(keyID domain.ID) int { return v.inflight[keyID] }
func (v *fakeOccupancyView) IsSaturated(keyID domain.ID) bool {
	return v.saturated[keyID]
}
func (v *fakeOccupancyView) Waiters(keyID domain.ID) int { return v.waiters[keyID] }

// newUpdateKeyApp monta o App com sessão de admin, o repositório falso (que
// registra UpdateMetadata) e, opcionalmente, a view de ocupação.
func newUpdateKeyApp(store keyStore, view domain.KeyOccupancyView) *App {
	sessStore := &mockSessionStore{sess: &domain.Session{
		ID: "sess-update", UserID: 1, OrgID: 1, Username: "admin",
		Role: domain.RoleAdmin, CSRFToken: "csrf-update",
	}}
	a := NewApp(nil, sessStore, nil, true, "")
	a.keyRepo = store
	if view != nil {
		a.SetKeyOccupancyView(view)
	}
	return a
}

// patchKey dispara PATCH /keys/{id} com sessão + CSRF e o corpo dado.
func patchKey(h http.Handler, keyID int64, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/api/web/admin/keys/%d", keyID), strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-CSRF-Token", "csrf-update")
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-update"})
	req.AddCookie(&http.Cookie{Name: "aipp_csrf", Value: "csrf-update"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestParseConcurrencyWaitCap: ausente/vazio/0 → nil (teto global); minutos
// vence milissegundos (é o que o admin digitou); negativo é erro legível.
func TestParseConcurrencyWaitCap(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	cases := []struct {
		name        string
		ms, minutes *int64
		wantNil     bool
		want        time.Duration
		wantErr     bool
	}{
		{"ausente", nil, nil, true, 0, false},
		{"0 em ms = padrão", i64(0), nil, true, 0, false},
		{"120000 ms", i64(120000), nil, false, 2 * time.Minute, false},
		{"90 s em ms", i64(90000), nil, false, 90 * time.Second, false},
		{"minutos vence ms", i64(120000), i64(3), false, 3 * time.Minute, false},
		{"0 minutos = padrão", nil, i64(0), true, 0, false},
		{"negativo em ms", i64(-1), nil, true, 0, true},
		{"negativo em minutos", nil, i64(-5), true, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, msg := parseConcurrencyWaitCap(tc.ms, tc.minutes)
			if tc.wantErr {
				if msg == "" {
					t.Fatalf("queria erro legível; got cap = %v msg = %q", got, msg)
				}
				return
			}
			if msg != "" {
				t.Fatalf("msg = %q, want vazio", msg)
			}
			if tc.wantNil {
				if got != nil {
					t.Fatalf("cap = %v, want nil", *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				t.Fatalf("cap = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestOccupancyText: cada trecho só quando há algo; vazio quando nada.
func TestOccupancyText(t *testing.T) {
	cases := map[[2]int]string{
		{0, 0}: "",
		{1, 0}: "1 em curso",
		{3, 0}: "3 em curso",
		{0, 1}: "1 na fila",
		{2, 3}: "2 em curso · 3 na fila",
	}
	for in, want := range cases {
		if got := occupancyText(in[0], in[1]); got != want {
			t.Errorf("occupancyText(%d, %d) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

// TestMsToMinutes: *int64/int64/int em minutos arredondados (mínimo 1); nil,
// zero e negativo → "" (campo em branco = padrão).
func TestMsToMinutes(t *testing.T) {
	ms := int64(120000)
	if got := msToMinutes(&ms); got != "2" {
		t.Errorf("msToMinutes(&120000) = %q, want 2", got)
	}
	if got := msToMinutes(int64(30000)); got != "1" {
		t.Errorf("msToMinutes(30000) = %q, want 1 (mínimo 1)", got)
	}
	if got := msToMinutes(int64(90000)); got != "2" {
		t.Errorf("msToMinutes(90000) = %q, want 2 (arredonda)", got)
	}
	if got := msToMinutes(5); got != "1" {
		t.Errorf("msToMinutes(5) = %q, want 1", got)
	}
	for _, v := range []any{(*int64)(nil), int64(0), int64(-5), "x"} {
		if got := msToMinutes(v); got != "" {
			t.Errorf("msToMinutes(%v) = %q, want vazio", v, got)
		}
	}
}

// TestApplyKeyOccupancy_WithAndWithoutView: sem a view, os campos ficam em
// zero e AUSENTES do JSON; com a view, em curso/ocupada/fila aparecem e o
// rodapé é montado — sem nunca estourar (nil-safe).
func TestApplyKeyOccupancy_WithAndWithoutView(t *testing.T) {
	keys := []keyListItem{
		{ID: 5, ProviderID: 3, Label: "ocupada", Status: "enabled"},
		{ID: 6, ProviderID: 3, Label: "livre", Status: "enabled"},
	}
	a := newUpdateKeyApp(&fakeKeyStore{}, nil)
	a.applyKeyOccupancy(keys)
	for _, k := range keys {
		b, err := json.Marshal(k)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, field := range []string{`"inflight"`, `"saturated"`, `"waiters"`, `"concurrency_wait_cap_ms"`} {
			if strings.Contains(string(b), field) {
				t.Errorf("sem a view, %s não deveria sair no JSON: %s", field, b)
			}
		}
		if k.Occupancy != "" {
			t.Errorf("sem a view, rodapé = %q, want vazio", k.Occupancy)
		}
	}

	view := &fakeOccupancyView{
		inflight:  map[domain.ID]int{5: 2},
		saturated: map[domain.ID]bool{5: true},
		waiters:   map[domain.ID]int{5: 1},
	}
	a = newUpdateKeyApp(&fakeKeyStore{}, view)
	a.applyKeyOccupancy(keys)
	b, _ := json.Marshal(keys[0])
	for _, want := range []string{`"inflight":2`, `"saturated":true`, `"waiters":1`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("cartão da ocupada: ausente %s em %s", want, b)
		}
	}
	if keys[0].Occupancy != "2 em curso · 1 na fila" {
		t.Errorf("rodapé da ocupada = %q, want %q", keys[0].Occupancy, "2 em curso · 1 na fila")
	}
	b, _ = json.Marshal(keys[1])
	for _, field := range []string{`"inflight"`, `"saturated"`, `"waiters"`} {
		if strings.Contains(string(b), field) {
			t.Errorf("cartão da livre não deveria ter %s: %s", field, b)
		}
	}
	if keys[1].Occupancy != "" {
		t.Errorf("rodapé da livre = %q, want vazio", keys[1].Occupancy)
	}
}

// TestKeyListItemFromDomain_ConcurrencyWaitCap: o teto da entidade vira
// milissegundos no DTO (arredondado para cima); nil fica ausente.
func TestKeyListItemFromDomain_ConcurrencyWaitCap(t *testing.T) {
	cap := 90 * time.Second
	item := keyListItemFromDomain(&domain.ProviderKey{ID: 1, ConcurrencyWaitCap: &cap})
	if item.ConcurrencyWaitCapMS == nil || *item.ConcurrencyWaitCapMS != 90000 {
		t.Errorf("ConcurrencyWaitCapMS = %v, want 90000", item.ConcurrencyWaitCapMS)
	}
	item = keyListItemFromDomain(&domain.ProviderKey{ID: 1})
	if item.ConcurrencyWaitCapMS != nil {
		t.Errorf("ConcurrencyWaitCapMS = %v, want nil", *item.ConcurrencyWaitCapMS)
	}
}

// TestUpdateKeyRoute_ConcurrencyWaitCap: o PATCH grava o teto — da API, em
// milissegundos; do formulário do painel, em minutos; ausente/vazio grava
// NULL (padrão); negativo é 400 com a envelope. Os demais campos de metadados
// seguem como antes.
func TestUpdateKeyRoute_ConcurrencyWaitCap(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int
		wantCap     *time.Duration
	}{
		{"API em ms", "application/json", `{"label":"chave","concurrency_wait_cap_ms":120000}`, http.StatusOK, ptrD(2 * time.Minute)},
		{"API ausente = padrão", "application/json", `{"label":"chave"}`, http.StatusOK, nil},
		{"API 0 = padrão", "application/json", `{"label":"chave","concurrency_wait_cap_ms":0}`, http.StatusOK, nil},
		{"formulário em minutos", "application/x-www-form-urlencoded", `label=chave&concurrency_wait_cap_min=3`, http.StatusOK, ptrD(3 * time.Minute)},
		{"formulário vazio = padrão", "application/x-www-form-urlencoded", `label=chave&concurrency_wait_cap_min=`, http.StatusOK, nil},
		{"API negativo", "application/json", `{"label":"chave","concurrency_wait_cap_ms":-1}`, http.StatusBadRequest, nil},
		{"formulário negativo", "application/x-www-form-urlencoded", `label=chave&concurrency_wait_cap_min=-2`, http.StatusBadRequest, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeKeyStore{}
			a := newUpdateKeyApp(store, nil)
			rec := patchKey(a.Handler(), 9, tc.contentType, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusOK {
				if store.updCalls != 0 {
					t.Errorf("UpdateMetadata chamado %d vez(es) com payload inválido, want 0", store.updCalls)
				}
				return
			}
			if store.updCalls != 1 || store.lastKeyID != 9 || store.updLabel != "chave" {
				t.Fatalf("UpdateMetadata: calls=%d key=%v label=%q, want 1/9/chave", store.updCalls, store.lastKeyID, store.updLabel)
			}
			if tc.wantCap == nil {
				if store.updWaitCap != nil {
					t.Fatalf("teto gravado = %v, want NULL", *store.updWaitCap)
				}
				return
			}
			if store.updWaitCap == nil || *store.updWaitCap != *tc.wantCap {
				t.Fatalf("teto gravado = %v, want %v", store.updWaitCap, tc.wantCap)
			}
		})
	}
}

// TestTemplateRenderer_Keys_Ocupada (RF-21): o cartão da chave ocupada leva o
// selo "ocupada" (tom de alerta) e o rodapé "N em curso · M na fila"; a chave
// livre não leva nenhum dos dois. O modal de edição tem o campo "Espera máxima
// por vaga" com o valor em minutos — e vazio quando a chave usa o padrão.
func TestTemplateRenderer_Keys_Ocupada(t *testing.T) {
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	sess := &sessionContext{UserID: 1, OrgID: 1, Username: "admin", Role: "admin", CSRFToken: "csrf"}
	ms := int64(120000)
	data := pageData{Title: "Chaves", ActiveNav: "keys", User: sess, CSRFToken: "csrf", Content: keysContent{
		Keys: []keyListItem{
			{ID: 5, ProviderID: 3, Label: "no limite", Status: "enabled", Inflight: 2, Saturated: true, Waiters: 1,
				Occupancy: "2 em curso · 1 na fila", ConcurrencyWaitCapMS: &ms},
			{ID: 6, ProviderID: 3, Label: "livre", Status: "enabled"},
			{ID: 7, ProviderID: 3, Label: "só em curso", Status: "enabled", Inflight: 1, Occupancy: "1 em curso"},
		},
		Providers: map[int64]string{3: "kimi"},
		KeyUsage:  map[int64]postgres.KeyUsageRow{},
		PlanUsage: map[int64]keyPlanUsage{},
	}}

	var buf strings.Builder
	if err := r.pages["pages/keys.html"].ExecuteTemplate(&buf, "layouts/base.html", data); err != nil {
		t.Fatalf("render keys failed: %v", err)
	}
	out := buf.String()

	// Legenda ganhou o item "ocupada".
	if !strings.Contains(out, `Ocupada</span><span>no limite de requisições simultâneas do provedor;`) {
		t.Error("legenda sem o item Ocupada")
	}

	// Cartão ocupado: selo + rodapé + campo com o valor em minutos.
	row := keyRowHTML(t, out, 5)
	for _, want := range []string{
		`<span class="c-status-badge c-status-badge--warning">ocupada</span>`,
		`>2 em curso · 1 na fila<`,
	} {
		if !strings.Contains(row, want) {
			t.Errorf("cartão ocupado: ausente %q", want)
		}
	}
	if !strings.Contains(out, `name="concurrency_wait_cap_min"`) || !strings.Contains(out, `value="2"`) {
		t.Error("modal de edição sem o campo de espera máxima com o valor em minutos (2)")
	}
	if !strings.Contains(out, "Espera máxima por vaga (minutos, opcional)") {
		t.Error("modal de edição sem o rótulo do campo de espera máxima")
	}

	// Cartão livre: nem selo, nem rodapé.
	free := keyRowHTML(t, out, 6)
	if strings.Contains(free, ">ocupada<") || strings.Contains(free, "em curso") || strings.Contains(free, "na fila") {
		t.Errorf("cartão livre não deveria ter selo nem rodapé de ocupação:\n%s", free)
	}

	// Só em curso: rodapé sem a fila.
	busy := keyRowHTML(t, out, 7)
	if !strings.Contains(busy, ">1 em curso<") || strings.Contains(busy, "na fila") {
		t.Errorf("cartão só em curso: rodapé = %q", busy)
	}

	// Totais: um selo "ocupada" e três campos de espera máxima (um por modal).
	if got := strings.Count(out, `>ocupada<`); got != 1 {
		t.Errorf("selos ocupada = %d, want 1", got)
	}
	if got := strings.Count(out, `name="concurrency_wait_cap_min"`); got != 3 {
		t.Errorf("campos de espera máxima = %d, want 3 (um por chave)", got)
	}
}

func ptrD(d time.Duration) *time.Duration { return &d }

// compile-time: a porta de ocupação é satisfeita pelo fake do teste.
var _ domain.KeyOccupancyView = (*fakeOccupancyView)(nil)
