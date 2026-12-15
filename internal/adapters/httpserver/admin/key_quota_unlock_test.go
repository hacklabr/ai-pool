package admin

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Desbloqueio pela leitura no teste de chaves (RF-15) — o engate do 429 com o
// corretor, injetado pelo setter, com um scheduler falso.
//
// O fluxo completo de testKey exige o KeyRepo concreto (PostgreSQL); aqui se
// prova o trecho novo: o que o caminho do 429 entrega ao corretor.
// =============================================================================

const (
	testOrg domain.OrganizationID = 1
	testKey domain.ID             = 42
)

// scheduledUnlock registra uma chamada a Schedule.
type scheduledUnlock struct {
	orgID  domain.OrganizationID
	keyID  domain.ID
	until  time.Time
	reason domain.KeyDisabledReason
	layer  string
}

// fakeQuotaUnlockScheduler implementa QuotaUnlockScheduler.
type fakeQuotaUnlockScheduler struct {
	mu    sync.Mutex
	calls []scheduledUnlock
}

func (f *fakeQuotaUnlockScheduler) Schedule(_ context.Context, orgID domain.OrganizationID, keyID domain.ID, previousUntil time.Time, previousReason domain.KeyDisabledReason, layer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, scheduledUnlock{orgID: orgID, keyID: keyID, until: previousUntil, reason: previousReason, layer: layer})
}

func (f *fakeQuotaUnlockScheduler) all() []scheduledUnlock {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]scheduledUnlock(nil), f.calls...)
}

// TestKeyTester_429_SchedulesQuotaUnlock: no 429 a data provisória, o motivo
// e a camada do limite vão para o corretor — que corrige em segundo plano.
func TestKeyTester_429_SchedulesQuotaUnlock(t *testing.T) {
	a := NewApp(nil, &mockSessionStore{}, nil, true, "")
	fake := &fakeQuotaUnlockScheduler{}
	a.SetQuotaUnlockCorrector(fake)
	kt := &keyTesterImpl{app: a}

	until := time.Now().Add(time.Hour)
	layer, _ := routing.ClassifyLimitLayer("kimi", http.StatusTooManyRequests, `{"error":"usage limit for this period"}`)
	kt.scheduleQuotaUnlock(context.Background(), testOrg, testKey, domain.ReasonQuotaExceeded, &until, layer)

	calls := fake.all()
	if len(calls) != 1 {
		t.Fatalf("agendamentos = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.orgID != testOrg || c.keyID != testKey {
		t.Errorf("agendado para org=%d key=%d, want org=%d key=%d", c.orgID, c.keyID, testOrg, testKey)
	}
	if !c.until.Equal(until) {
		t.Errorf("data provisória = %v, want %v", c.until, until)
	}
	if c.reason != domain.ReasonQuotaExceeded {
		t.Errorf("reason = %q, want quota_exceeded", c.reason)
	}
	if c.layer != routing.LimitLayerWindow5h {
		t.Errorf("layer = %q, want %q", c.layer, routing.LimitLayerWindow5h)
	}
}

// TestKeyTester_ScheduleQuotaUnlock_SkipsNonQuota: auth (401/403) não tem
// data para corrigir; 429 sem data idem. Nada é agendado.
func TestKeyTester_ScheduleQuotaUnlock_SkipsNonQuota(t *testing.T) {
	until := time.Now().Add(time.Hour)
	cases := []struct {
		name   string
		reason domain.KeyDisabledReason
		until  *time.Time
	}{
		{"auth_com_data", domain.ReasonAuthFailed, &until},
		{"cota_sem_data", domain.ReasonQuotaExceeded, nil},
		{"motivo_vazio", "", &until},
		{"cota_mensal_ancorada (#72)", domain.ReasonQuotaMonthly, &until},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewApp(nil, &mockSessionStore{}, nil, true, "")
			fake := &fakeQuotaUnlockScheduler{}
			a.SetQuotaUnlockCorrector(fake)
			kt := &keyTesterImpl{app: a}
			kt.scheduleQuotaUnlock(context.Background(), testOrg, testKey, tc.reason, tc.until, routing.LimitLayerOther)
			if len(fake.all()) != 0 {
				t.Errorf("agendamentos = %d, want 0", len(fake.all()))
			}
		})
	}
}

// TestKeyTester_ScheduleQuotaUnlock_NilCorrector_NoPanic: sem corretor
// (ausente, nil explícito ou ponteiro concreto nil dentro da interface) o
// teste de chaves segue sem pânico.
func TestKeyTester_ScheduleQuotaUnlock_NilCorrector_NoPanic(t *testing.T) {
	until := time.Now().Add(time.Hour)
	cases := []struct {
		name string
		set  func(a *App)
	}{
		{"ausente", func(*App) {}},
		{"nil", func(a *App) { a.SetQuotaUnlockCorrector(nil) }},
		{"ponteiro_concreto_nil", func(a *App) { a.SetQuotaUnlockCorrector((*routing.QuotaUnlockCorrector)(nil)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewApp(nil, &mockSessionStore{}, nil, true, "")
			tc.set(a)
			kt := &keyTesterImpl{app: a}
			kt.scheduleQuotaUnlock(context.Background(), testOrg, testKey, domain.ReasonQuotaExceeded, &until, routing.LimitLayerWindow5h)
		})
	}
}

// TestDecideTestAction_429MeetsQuotaUnlockPreconditions: a decisão do 429
// sempre produz quota_exceeded com data — as pré-condições que o engate do
// corretor exige; 401/403 produzem auth_failed (sem data), que o engate pula.
func TestDecideTestAction_429MeetsQuotaUnlockPreconditions(t *testing.T) {
	for _, body := range [][]byte{nil, []byte(`{"error":"rate limited"}`), []byte(`{"retry-after": 60}`)} {
		_, reason, until, persist := decideTestAction("kimi", http.StatusTooManyRequests, http.Header{}, body, nil)
		if !persist || reason != domain.ReasonQuotaExceeded || until == nil {
			t.Errorf("429 (body=%q): persist=%v reason=%q until=%v, want true/quota_exceeded/data", body, persist, reason, until)
		}
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		_, reason, until, _ := decideTestAction("kimi", status, http.Header{}, []byte(`nope`), nil)
		if reason != domain.ReasonAuthFailed || until != nil {
			t.Errorf("%d: reason=%q until=%v, want auth_failed sem data", status, reason, until)
		}
	}
}
