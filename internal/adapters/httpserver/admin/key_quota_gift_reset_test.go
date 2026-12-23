package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/quota"
)

// =============================================================================
// Testes do botão "antecipar renovação" (gift reset da Z.ai) no fragmento de
// cota: o botão no GET e o desfecho do consumo no POST — reativação da chave,
// mensagens e estados, tudo com fakes, sem banco.
// =============================================================================

// fakeKeyGiftService stub da porta KeyGiftResetService.
type fakeKeyGiftService struct {
	gifts     map[domain.QuotaWindowKind]domain.QuotaGiftReset
	listErr   error
	useErr    error
	used      domain.QuotaGiftReset
	useKind   domain.QuotaWindowKind
	listCalls int
	useCalls  int
}

func (f *fakeKeyGiftService) GiftResets(context.Context, domain.OrganizationID, domain.ID) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.gifts, nil
}

func (f *fakeKeyGiftService) UseGiftReset(_ context.Context, _ domain.OrganizationID, _ domain.ID, kind domain.QuotaWindowKind) (domain.QuotaGiftReset, error) {
	f.useCalls++
	f.useKind = kind
	if f.useErr != nil {
		return domain.QuotaGiftReset{}, f.useErr
	}
	return f.used, nil
}

// giftFarInFuture é um gift folgado (longe de expirar e de urgência).
func giftFarInFuture() domain.QuotaGiftReset {
	return domain.QuotaGiftReset{RecordID: 42, ExpireAt: time.Now().Add(48 * time.Hour), GrantType: "GLOBAL"}
}

// newGiftApp monta o App da sessão de admin com os três serviços falsos:
// cota, gift e repositório de chaves (+ auditoria).
func newGiftApp(t *testing.T, svc KeyQuotaService, gift KeyGiftResetService, store *fakeKeyStore) (*App, *fakeAuditStore) {
	t.Helper()
	a := newKeyQuotaTestAppInstance(t, domain.RoleAdmin, svc)
	if gift != nil {
		a.SetGiftResetService(gift)
	}
	if store != nil {
		a.keyRepo = store
	}
	audit := &fakeAuditStore{}
	a.auditRepo = audit
	return a, audit
}

// quotaSnapshotZai monta uma fotografia Z.ai com 5h e semanal nos percentuais
// informados.
func quotaSnapshotZai(used5h, usedWeekly float64) domain.QuotaSnapshot {
	reset := time.Now().Add(24 * time.Hour)
	return domain.QuotaSnapshot{
		KeyID: 7, ProviderID: 3, Source: "zai", PlanLabel: "GLM Coding Lite",
		ReadAt: time.Now(),
		Windows: []domain.QuotaWindow{
			{Kind: domain.QuotaWindow5h, Label: "5h", UsedPct: ptrF(used5h), ResetAt: &reset},
			{Kind: domain.QuotaWindowWeekly, Label: "semanal", UsedPct: ptrF(usedWeekly), ResetAt: &reset},
		},
	}
}

// getQuotaFragment dispara o GET do fragmento com sessão de admin.
func getQuotaFragment(h http.Handler, keyID int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/web/admin/keys/%d/quota", keyID), nil)
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-quota"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// postGiftReset dispara o POST do botão (form HTMX) com sessão + CSRF.
func postGiftReset(h http.Handler, keyID int64, window string) *httptest.ResponseRecorder {
	form := url.Values{"window": {window}}
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/web/admin/keys/%d/quota/gift-reset", keyID),
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-quota"})
	req.AddCookie(&http.Cookie{Name: "aipp_csrf", Value: "csrf-test"})
	req.Header.Set("X-CSRF-Token", "csrf-test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestGiftReset_GET_BotaoPorJanela: janela com gift mostra o botão ligado ao
// POST da chave, com a janela no hx-vals; janela sem gift não mostra botão.
func TestGiftReset_GET_BotaoPorJanela(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(42.5, 100)} // folga 57,5% — habilitado
	gift := &fakeKeyGiftService{gifts: map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftFarInFuture(),
	}}
	a, _ := newGiftApp(t, svc, gift, &fakeKeyStore{})
	h := a.Handler()

	rec := getQuotaFragment(h, 7)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `hx-post="/api/web/admin/keys/7/quota/gift-reset"`) {
		t.Errorf("fragmento sem o botão de gift: %s", body)
	}
	if !strings.Contains(body, `"window": "weekly"`) {
		t.Errorf("botão sem a janela no hx-vals: %s", body)
	}
	if !strings.Contains(body, `hx-swap="none"`) || !strings.Contains(body, `id="key-quota-actions-7"`) {
		t.Errorf("gift deveria atualizar as ações por OOB sem conteúdo principal: %s", body)
	}
	if strings.Contains(body, `"window": "5h"`) {
		t.Errorf("janela 5h sem gift não deve ter botão: %s", body)
	}
	if !strings.Contains(body, "expira ") {
		t.Errorf("botão sem a expiração no title: %s", body)
	}
}

// TestGiftReset_GET_JanelaFrescaDesabilitada: folga >= 95% → botão desabilitado,
// sem hx-post (o gift é não-renovável; gastar numa janela fresca é desperdício).
func TestGiftReset_GET_JanelaFrescaDesabilitada(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(3, 100)} // folga 97%
	gift := &fakeKeyGiftService{gifts: map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindow5h: giftFarInFuture(),
	}}
	a, _ := newGiftApp(t, svc, gift, &fakeKeyStore{})
	h := a.Handler()

	body := getQuotaFragment(h, 7).Body.String()
	if !strings.Contains(body, "c-key-actions__quota-gift") || !strings.Contains(body, "disabled") {
		t.Errorf("janela fresca deve renderizar botão desabilitado: %s", body)
	}
	if strings.Contains(body, "hx-post") {
		t.Errorf("botão desabilitado não deve ter hx-post: %s", body)
	}
}

// TestGiftReset_GET_UrgenteEGiftExpirando: gift a menos de uma hora da
// expiração ganha o tom de urgência.
func TestGiftReset_GET_UrgenteEGiftExpirando(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(100, 20)} // esgotada
	gift := &fakeKeyGiftService{gifts: map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: {RecordID: 9, ExpireAt: time.Now().Add(30 * time.Minute)},
	}}
	a, _ := newGiftApp(t, svc, gift, &fakeKeyStore{})
	h := a.Handler()

	body := getQuotaFragment(h, 7).Body.String()
	if !strings.Contains(body, "c-key-actions__quota-gift--urgent") {
		t.Errorf("gift expirando deve ganhar urgência: %s", body)
	}
}

// TestGiftReset_GET_SemServicoSemBotao: sem serviço injetado, o fragmento
// continua com a cota e sem botão.
func TestGiftReset_GET_SemServicoSemBotao(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(42.5, 100)}
	a, _ := newGiftApp(t, svc, nil, &fakeKeyStore{})
	h := a.Handler()

	body := getQuotaFragment(h, 7).Body.String()
	if strings.Contains(body, "c-key-actions__quota-gift") {
		t.Errorf("sem serviço não deve haver botão de gift: %s", body)
	}
}

// TestGiftReset_GET_KimiNaoConsultaGift: fotografia de origem kimi não
// consulta gifts — a extensão é da Z.ai, e a consulta decifraria a chave à
// toa só para receber not_supported.
func TestGiftReset_GET_KimiNaoConsultaGift(t *testing.T) {
	snap := quotaSnapshotZai(42.5, 100)
	snap.Source = "kimi"
	gift := &fakeKeyGiftService{gifts: map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftFarInFuture(),
	}}
	a, _ := newGiftApp(t, &fakeKeyQuotaService{snap: snap}, gift, &fakeKeyStore{})
	h := a.Handler()

	body := getQuotaFragment(h, 7).Body.String()
	if gift.listCalls != 0 {
		t.Errorf("kimi não deve consultar gifts: %d chamadas", gift.listCalls)
	}
	if strings.Contains(body, "c-key-actions__quota-gift") {
		t.Errorf("kimi não deve ter botão de gift: %s", body)
	}
}

// TestGiftReset_POST_ReativaChave: consumo com sucesso numa chave
// auto_disabled por quota_exceeded e sem janela esgotada → reativação pela
// guarda da reativação manual + auditoria do consumo.
func TestGiftReset_POST_ReativaChave(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)} // nada esgotada
	gift := &fakeKeyGiftService{used: giftFarInFuture()}
	reason := domain.ReasonQuotaExceeded
	store := &fakeKeyStore{key: &domain.ProviderKey{
		ID: 7, Status: domain.KeyStatusAutoDisabled, DisabledReason: &reason,
	}}
	a, audit := newGiftApp(t, svc, gift, store)

	rec := postGiftReset(a.Handler(), 7, "weekly")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "chave reativada e de volta ao pool") {
		t.Errorf("fragmento sem o desfecho de reativação: %s", body)
	}
	if !strings.Contains(body, "c-quota__giftmsg--success") {
		t.Errorf("desfecho deve ter tom de sucesso: %s", body)
	}
	for _, id := range []string{"key-quota-7-5h", "key-quota-7-weekly", "key-quota-7-monthly", "key-quota-actions-7"} {
		if strings.Count(body, `id="`+id+`"`) != 1 || !strings.Contains(body, "hx-swap-oob") {
			t.Errorf("gift deveria atualizar %s por OOB: %s", id, body)
		}
	}
	if store.reactivations != 1 || store.reactKeyID != 7 {
		t.Errorf("reativação não aplicada: %+v", store)
	}
	if gift.useKind != domain.QuotaWindowWeekly {
		t.Errorf("janela consumida = %s, want weekly", gift.useKind)
	}
	found := false
	for _, e := range audit.entries {
		if e.Action == "provider_key.gift_reset_use" {
			found = true
			meta, ok := e.Metadata.(map[string]any)
			if !ok || meta["window"] != "weekly" || meta["reactivated"] != true {
				t.Errorf("metadata do evento errada: %+v", e.Metadata)
			}
		}
	}
	if !found {
		t.Errorf("auditoria sem provider_key.gift_reset_use: %+v", audit.entries)
	}
}

// TestGiftReset_POST_OutraJanelaEsgotada: gift aplicado mas 5h esgotada →
// chave NÃO reativa; mensagem aponta a janela que continua bloqueando.
func TestGiftReset_POST_OutraJanelaEsgotada(t *testing.T) {
	// snapshot semanal renovada (a consumida) e 5h ainda esgotada:
	snap := quotaSnapshotZai(100, 10)
	gift := &fakeKeyGiftService{used: giftFarInFuture()}
	reason := domain.ReasonQuotaExceeded
	store := &fakeKeyStore{key: &domain.ProviderKey{
		ID: 7, Status: domain.KeyStatusAutoDisabled, DisabledReason: &reason,
	}}
	a, _ := newGiftApp(t, &fakeKeyQuotaService{snap: snap}, gift, store)

	rec := postGiftReset(a.Handler(), 7, "weekly")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "segue bloqueada por outra janela") {
		t.Errorf("mensagem deve apontar a outra janela: %s", body)
	}
	if store.reactivations != 0 {
		t.Errorf("chave reativada com janela esgotada: %+v", store)
	}
}

// TestGiftReset_POST_ManualDisabledNaoReativa: reativação é decisão do admin —
// o gift só renova a janela.
func TestGiftReset_POST_ManualDisabledNaoReativa(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)}
	gift := &fakeKeyGiftService{used: giftFarInFuture()}
	reason := domain.ReasonManual
	store := &fakeKeyStore{key: &domain.ProviderKey{
		ID: 7, Status: domain.KeyStatusManualDisabled, DisabledReason: &reason,
	}}
	a, _ := newGiftApp(t, svc, gift, store)

	body := postGiftReset(a.Handler(), 7, "weekly").Body.String()
	if !strings.Contains(body, "janela semanal renovada") || strings.Contains(body, "reativada") {
		t.Errorf("manual_disabled deve renovar sem reativar: %s", body)
	}
	if store.reactivations != 0 {
		t.Errorf("manual_disabled reativada pelo gift: %+v", store)
	}
}

// TestGiftReset_POST_SemGift: consumo sem gift disponível → mensagem clara no
// fragmento, sem tocar na chave.
func TestGiftReset_POST_SemGift(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)}
	gift := &fakeKeyGiftService{useErr: quota.ErrNoGiftAvailable}
	store := &fakeKeyStore{key: &domain.ProviderKey{ID: 7, Status: domain.KeyStatusEnabled}}
	a, audit := newGiftApp(t, svc, gift, store)

	rec := postGiftReset(a.Handler(), 7, "weekly")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (falhas de gift são fragmento, não erro HTTP); body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sem gift reset disponível para esta janela") {
		t.Errorf("mensagem de ausência de gift ausente: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "c-quota__giftmsg--error") {
		t.Errorf("desfecho de falha deve ter tom de erro: %s", rec.Body.String())
	}
	if len(audit.entries) != 0 {
		t.Errorf("falha de consumo não deve auditar sucesso: %+v", audit.entries)
	}
}

// TestGiftReset_POST_ProvedorSemGift: leitor sem a extensão → texto próprio.
func TestGiftReset_POST_ProvedorSemGift(t *testing.T) {
	svc := &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)}
	gift := &fakeKeyGiftService{useErr: quota.ErrGiftUnsupported}
	store := &fakeKeyStore{key: &domain.ProviderKey{ID: 7, Status: domain.KeyStatusEnabled}}
	a, _ := newGiftApp(t, svc, gift, store)

	if body := postGiftReset(a.Handler(), 7, "weekly").Body.String(); !strings.Contains(body, "este provedor não tem reset bancado") {
		t.Errorf("mensagem de provedor sem gift ausente: %s", body)
	}
}

// TestGiftReset_POST_JanelaInvalida: mensal não tem reset bancado.
func TestGiftReset_POST_JanelaInvalida(t *testing.T) {
	a, _ := newGiftApp(t, &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)}, &fakeKeyGiftService{}, &fakeKeyStore{})

	if body := postGiftReset(a.Handler(), 7, "monthly").Body.String(); !strings.Contains(body, "janela sem reset bancado") {
		t.Errorf("mensal deve ser recusado: %s", body)
	}
}

// TestGiftReset_POST_SemServico: sem serviço injetado → aviso muted.
func TestGiftReset_POST_SemServico(t *testing.T) {
	a, _ := newGiftApp(t, &fakeKeyQuotaService{snap: quotaSnapshotZai(10, 10)}, nil, &fakeKeyStore{})

	if body := postGiftReset(a.Handler(), 7, "weekly").Body.String(); !strings.Contains(body, "consumo de gift reset não configurado") {
		t.Errorf("aviso de serviço ausente: %s", body)
	}
}
