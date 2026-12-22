package admin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do disable manual (POST /api/web/admin/keys/{id}/force-disable) —
// RF-22, #68. A chave auto-desativada também pode ser desativada de vez pelo
// admin: a transição grava manual_disabled (motivo manual, sem data de retorno),
// a auditoria registra o estado anterior e o LRU recebe UMA notificação de
// saída. Fakes para o repositório, a auditoria e o notificador — sem banco.
// =============================================================================

// fakeKeyStore registra GetByID/TransitionToManualDisabled e os argumentos
// de UpdateMetadata (edição de metadados, #67); as demais operações (não
// exercitadas aqui) devolvem zero value.
type fakeKeyStore struct {
	key         *domain.ProviderKey
	getErr      error
	transErr    error
	transitions int
	lastOrgID   domain.OrganizationID
	lastKeyID   domain.ID

	// Reactivate (gift reset, reativação manual): contagem e últimos argumentos.
	reactivations int
	reactOrgID    domain.OrganizationID
	reactKeyID    domain.ID

	// UpdateMetadata (edição): contagem e últimos argumentos recebidos.
	updCalls   int
	updLabel   string
	updWaitCap *time.Duration
	updErr     error
}

func (f *fakeKeyStore) GetByID(_ context.Context, _ domain.OrganizationID, _ domain.ID) (*domain.ProviderKey, error) {
	return f.key, f.getErr
}

func (f *fakeKeyStore) TransitionToManualDisabled(_ context.Context, orgID domain.OrganizationID, keyID domain.ID) error {
	f.transitions++
	f.lastOrgID, f.lastKeyID = orgID, keyID
	return f.transErr
}

func (f *fakeKeyStore) Create(context.Context, *domain.ProviderKey) (domain.ID, error) {
	return 0, errors.New("fakeKeyStore: Create não é usado neste teste")
}

func (f *fakeKeyStore) ListAll(context.Context, domain.OrganizationID) ([]domain.ProviderKey, error) {
	return nil, nil
}

func (f *fakeKeyStore) UpdateMetadata(_ context.Context, orgID domain.OrganizationID, keyID domain.ID, label string, _ *string, _ *string, _ *time.Time, _ *int64, waitCap *time.Duration) error {
	f.updCalls++
	f.lastOrgID, f.lastKeyID, f.updLabel, f.updWaitCap = orgID, keyID, label, waitCap
	return f.updErr
}

func (f *fakeKeyStore) Delete(context.Context, domain.OrganizationID, domain.ID) error { return nil }

func (f *fakeKeyStore) Reactivate(_ context.Context, orgID domain.OrganizationID, keyID domain.ID) error {
	f.reactivations++
	f.reactOrgID, f.reactKeyID = orgID, keyID
	return nil
}

func (f *fakeKeyStore) ApplyTestStatus(context.Context, domain.OrganizationID, domain.ID, bool, domain.KeyDisabledReason, *time.Time, *string) error {
	return nil
}

// fakeAuditStore captura os eventos de auditoria (Append); List não é usado.
type fakeAuditStore struct {
	entries []postgres.AuditEntry
}

func (f *fakeAuditStore) Append(_ context.Context, e postgres.AuditEntry) error {
	f.entries = append(f.entries, e)
	return nil
}

func (f *fakeAuditStore) List(context.Context, int64, postgres.AuditFilter, int, int) ([]postgres.AuditLogEntry, int, error) {
	return nil, 0, nil
}

// fakePoolNotifier registra as notificações de saída de chave do LRU.
type fakePoolNotifier struct {
	calls  int
	keyIDs []domain.ID
	err    error
}

func (f *fakePoolNotifier) OnKeyDisabled(_ context.Context, keyID domain.ID) error {
	f.calls++
	f.keyIDs = append(f.keyIDs, keyID)
	return f.err
}

// newManualDisableApp monta o App com sessão de admin, o repositório e a
// auditoria falsos e o notificador injetado (pode ser nil: sem notificador).
func newManualDisableApp(store keyStore, notifier keyPoolNotifier) (*App, *fakeAuditStore) {
	audit := &fakeAuditStore{}
	sessStore := &mockSessionStore{sess: &domain.Session{
		ID: "sess-disable", UserID: 1, OrgID: 1, Username: "admin",
		Role: domain.RoleAdmin, CSRFToken: "csrf-disable",
	}}
	a := NewApp(nil, sessStore, nil, true, "")
	a.keyRepo = store
	a.auditRepo = audit
	a.SetKeyPoolNotifier(notifier)
	return a, audit
}

// postForceDisable dispara POST /keys/{id}/force-disable com sessão + CSRF.
func postForceDisable(h http.Handler, keyID int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/web/admin/keys/%d/force-disable", keyID), nil)
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-disable"})
	req.AddCookie(&http.Cookie{Name: "aipp_csrf", Value: "csrf-disable"})
	req.Header.Set("X-CSRF-Token", "csrf-disable")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// assertManualDisableOK confere o envelope de sucesso, a transição no
// repositório (exatamente uma, para a chave e a org da sessão) e o evento de
// auditoria provider_key.manual_disable com a metadata esperada.
func assertManualDisableOK(t *testing.T, rec *httptest.ResponseRecorder, store *fakeKeyStore, audit *fakeAuditStore, keyID int64, wantMetadata map[string]any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"status":"manual_disabled"}` {
		t.Errorf("body = %s, want {\"status\":\"manual_disabled\"}", body)
	}
	if store.transitions != 1 || store.lastKeyID != domain.ID(keyID) || store.lastOrgID != 1 {
		t.Errorf("transição: calls=%d key=%d org=%d, want 1, %d, 1", store.transitions, store.lastKeyID, store.lastOrgID, keyID)
	}
	if len(audit.entries) != 1 {
		t.Fatalf("auditoria: %d eventos, want 1", len(audit.entries))
	}
	e := audit.entries[0]
	if e.Action != "provider_key.manual_disable" || e.EntityType != "provider_key" ||
		e.OrganizationID != 1 || e.EntityID == nil || *e.EntityID != keyID ||
		e.ActorUserID == nil || *e.ActorUserID != 1 {
		t.Errorf("evento = %+v, want manual_disable provider_key #%d org 1 ator 1", e, keyID)
	}
	md, ok := e.Metadata.(map[string]any)
	if !ok {
		t.Fatalf("metadata tem tipo %T, want map[string]any", e.Metadata)
	}
	if len(md) != len(wantMetadata) {
		t.Errorf("metadata = %v, want exatamente as chaves de %v", md, wantMetadata)
	}
	for k, want := range wantMetadata {
		if md[k] != want {
			t.Errorf("metadata[%q] = %v, want %v", k, md[k], want)
		}
	}
}

// TestForceDisableRoute_AutoDisabled: o caso da #68 — chave auto-desativada
// (motivo quota_exceeded, com data de retorno) vira manual_disabled; a
// auditoria carrega o estado anterior (data em RFC3339 UTC) e o LRU é
// notificado exatamente uma vez, com o id da chave.
func TestForceDisableRoute_AutoDisabled(t *testing.T) {
	until := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	reason := domain.ReasonQuotaExceeded
	store := &fakeKeyStore{key: &domain.ProviderKey{
		ID: 7, OrgID: 1, Status: domain.KeyStatusAutoDisabled,
		DisabledReason: &reason, DisabledUntil: &until,
	}}
	notifier := &fakePoolNotifier{}
	a, audit := newManualDisableApp(store, notifier)

	rec := postForceDisable(a.Handler(), 7)
	assertManualDisableOK(t, rec, store, audit, 7, map[string]any{
		"status":                  "manual_disabled",
		"previous_status":         "auto_disabled",
		"previous_reason":         "quota_exceeded",
		"previous_disabled_until": "2026-12-16T12:00:00Z",
	})
	if notifier.calls != 1 || len(notifier.keyIDs) != 1 || notifier.keyIDs[0] != 7 {
		t.Errorf("LRU: calls=%d keys=%v, want 1 chamada com a chave 7", notifier.calls, notifier.keyIDs)
	}
}

// TestForceDisableRoute_Enabled: chave ativa → manual_disabled como hoje; sem
// motivo nem data anteriores, a auditoria registra null nos dois campos.
func TestForceDisableRoute_Enabled(t *testing.T) {
	store := &fakeKeyStore{key: &domain.ProviderKey{ID: 3, OrgID: 1, Status: domain.KeyStatusEnabled}}
	notifier := &fakePoolNotifier{}
	a, audit := newManualDisableApp(store, notifier)

	rec := postForceDisable(a.Handler(), 3)
	assertManualDisableOK(t, rec, store, audit, 3, map[string]any{
		"status":                  "manual_disabled",
		"previous_status":         "enabled",
		"previous_reason":         nil,
		"previous_disabled_until": nil,
	})
	if notifier.calls != 1 || len(notifier.keyIDs) != 1 || notifier.keyIDs[0] != 3 {
		t.Errorf("LRU: calls=%d keys=%v, want 1 chamada com a chave 3", notifier.calls, notifier.keyIDs)
	}
}

// TestForceDisableRoute_NoNotifier: sem notificador injetado o disable funciona
// igual (200 + transição + auditoria) — nada quebra.
func TestForceDisableRoute_NoNotifier(t *testing.T) {
	store := &fakeKeyStore{key: &domain.ProviderKey{ID: 7, OrgID: 1, Status: domain.KeyStatusAutoDisabled}}
	a, audit := newManualDisableApp(store, nil)

	rec := postForceDisable(a.Handler(), 7)
	assertManualDisableOK(t, rec, store, audit, 7, map[string]any{
		"status":                  "manual_disabled",
		"previous_status":         "auto_disabled",
		"previous_reason":         nil,
		"previous_disabled_until": nil,
	})
}

// TestForceDisableRoute_NotifierError: falha ao notificar o LRU NÃO falha o
// request — a transição e a auditoria ficam; o erro vira um aviso no logger
// injetado, com o key_id e o erro (só isso). Sem logger injetado, também
// não quebra.
func TestForceDisableRoute_NotifierError(t *testing.T) {
	store := &fakeKeyStore{key: &domain.ProviderKey{ID: 7, OrgID: 1, Status: domain.KeyStatusEnabled}}
	notifier := &fakePoolNotifier{err: errors.New("lru indisponível")}
	a, audit := newManualDisableApp(store, notifier)
	var logs bytes.Buffer
	a.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))

	rec := postForceDisable(a.Handler(), 7)
	assertManualDisableOK(t, rec, store, audit, 7, map[string]any{
		"status":                  "manual_disabled",
		"previous_status":         "enabled",
		"previous_reason":         nil,
		"previous_disabled_until": nil,
	})
	if notifier.calls != 1 {
		t.Errorf("LRU: calls=%d, want 1 (a falha não impede a tentativa)", notifier.calls)
	}
	out := logs.String()
	for _, want := range []string{"level=WARN", "LRU notification on manual disable failed", "key_id=7", "lru indisponível"} {
		if !strings.Contains(out, want) {
			t.Errorf("log sem %q: %s", want, out)
		}
	}

	// Sem logger: mesma coisa, sem pânico e sem saída.
	notifier = &fakePoolNotifier{err: errors.New("lru indisponível")}
	a, audit = newManualDisableApp(store, notifier)
	rec = postForceDisable(a.Handler(), 7)
	if rec.Code != http.StatusOK {
		t.Errorf("sem logger: status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if len(audit.entries) != 1 {
		t.Errorf("sem logger: auditoria com %d eventos, want 1", len(audit.entries))
	}
}

// TestForceDisableRoute_NotFound: chave inexistente → 404 com o envelope de
// sempre, SEM transição, sem notificação e sem auditoria; a falha de leitura
// do estado anterior (que não seja not-found) vira 500 e também não toca nada.
func TestForceDisableRoute_NotFound(t *testing.T) {
	store := &fakeKeyStore{getErr: postgres.ErrNotFound}
	notifier := &fakePoolNotifier{}
	a, audit := newManualDisableApp(store, notifier)

	rec := postForceDisable(a.Handler(), 99)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
		t.Fatalf("status = %d body=%s, want 404 not_found", rec.Code, rec.Body.String())
	}

	store.getErr = errors.New("db down")
	rec = postForceDisable(a.Handler(), 7)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}

	if store.transitions != 0 || notifier.calls != 0 || len(audit.entries) != 0 {
		t.Errorf("nada deveria ter sido escrito: transições=%d notificações=%d auditoria=%d",
			store.transitions, notifier.calls, len(audit.entries))
	}
}

// TestKeyPreviousState_AuditMetadata: a metadata é nil-safe — motivo e data
// ausentes saem como null (nunca string vazia); a data sempre em RFC3339 UTC,
// mesmo vindo em outro fuso.
func TestKeyPreviousState_AuditMetadata(t *testing.T) {
	reason := domain.ReasonNoPlan
	brasil := time.Date(2026, 12, 16, 9, 0, 0, 0, time.FixedZone("-03", -3*3600))

	got := keyPreviousState{status: domain.KeyStatusAutoDisabled}.auditMetadata()
	for k, want := range map[string]any{
		"status": "manual_disabled", "previous_status": "auto_disabled",
		"previous_reason": nil, "previous_disabled_until": nil,
	} {
		if got[k] != want {
			t.Errorf("sem motivo/data: metadata[%q] = %v, want %v", k, got[k], want)
		}
	}

	got = keyPreviousState{
		status: domain.KeyStatusAutoDisabled, reason: &reason, disabledUntil: &brasil,
	}.auditMetadata()
	if got["previous_reason"] != "no_plan" {
		t.Errorf("previous_reason = %v, want no_plan", got["previous_reason"])
	}
	if got["previous_disabled_until"] != "2026-12-16T12:00:00Z" {
		t.Errorf("previous_disabled_until = %v, want 2026-12-16T12:00:00Z (RFC3339 UTC)", got["previous_disabled_until"])
	}
}
