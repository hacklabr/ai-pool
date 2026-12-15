package routing

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Mocks e fakes para testes do routing engine.
// =============================================================================

// fakeKeyRepoPort implementa routing.KeyRepoPort para testes.
type fakeKeyRepoPort struct {
	mu                sync.Mutex
	transitions       int // quantas vezes TransitionToAutoDisabled foi chamado
	lastReason        domain.KeyDisabledReason
	lastDisabledUntil time.Time
	lastErrorCount    int
	lastHint          *string
	returnErr         error
	// planRenewal é o que GetPlanRenewalDate devolve (nil = sem data de
	// renovação); renewalErr simula falha nessa leitura; renewalCalls conta as
	// consultas — os testes provam que elas só acontecem no limiar de uma
	// recusa mensal (#72), nunca abaixo dele nem nas demais recusas.
	planRenewal  *time.Time
	renewalErr   error
	renewalCalls int
}

func (f *fakeKeyRepoPort) TransitionToAutoDisabled(
	_ context.Context,
	_ domain.OrganizationID,
	_ domain.ID,
	reason domain.KeyDisabledReason,
	disabledUntil time.Time,
	errorCount int,
	_ int,
	hint *string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.returnErr != nil {
		return f.returnErr
	}
	f.transitions++
	f.lastReason = reason
	f.lastDisabledUntil = disabledUntil
	f.lastErrorCount = errorCount
	f.lastHint = hint
	return nil
}

func (f *fakeKeyRepoPort) GetPlanRenewalDate(_ context.Context, _ domain.OrganizationID, _ domain.ID) (*time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewalCalls++
	if f.renewalErr != nil {
		return nil, f.renewalErr
	}
	return f.planRenewal, nil
}

func (f *fakeKeyRepoPort) renewalCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.renewalCalls
}

// fakeLRUStore captura chamadas OnKeyDisabled/OnKeyReenabled para asserção.
type fakeLRUStore struct {
	disabled  map[domain.ID]bool
	reenabled map[domain.ID]bool
	markUsed  map[domain.ID]int
}

func newFakeLRUStore() *fakeLRUStore {
	return &fakeLRUStore{
		disabled:  make(map[domain.ID]bool),
		reenabled: make(map[domain.ID]bool),
		markUsed:  make(map[domain.ID]int),
	}
}

func (f *fakeLRUStore) PickLeastUsed(_ context.Context, _ domain.ID, _ []domain.ID) (*domain.KeyCandidate, error) {
	return nil, domain.ErrNoKeysAvailable
}
func (f *fakeLRUStore) MarkUsed(_ context.Context, keyID domain.ID) error {
	f.markUsed[keyID]++
	return nil
}
func (f *fakeLRUStore) OnKeyDisabled(_ context.Context, keyID domain.ID) error {
	f.disabled[keyID] = true
	return nil
}
func (f *fakeLRUStore) OnKeyReenabled(_ context.Context, keyID domain.ID, _ domain.ID) error {
	f.reenabled[keyID] = true
	return nil
}

func (f *fakeLRUStore) EnsureCandidate(_ context.Context, _ domain.ID, _ domain.ID) error {
	return nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeAuditor captura eventos de auditoria para asserção (issue #19).
type fakeAuditor struct {
	mu      sync.Mutex
	events  []string
	metas   []map[string]any
	failErr error
}

func (f *fakeAuditor) AppendKeyTransition(
	_ context.Context,
	_ domain.OrganizationID,
	_ domain.ID,
	action string,
	metadata any,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.events = append(f.events, action)
	if m, ok := metadata.(map[string]any); ok {
		f.metas = append(f.metas, m)
	}
	return nil
}

// =============================================================================
// AutoDisableManager
// =============================================================================

func newAutoDisableManagerForTest(t *testing.T, now time.Time) (*AutoDisableManager, *fakeKeyRepoPort, *fakeLRUStore) {
	t.Helper()
	fakeRepo := &fakeKeyRepoPort{}
	fakeLRU := newFakeLRUStore()
	parsers := NewParserRegistry()
	cfg := AutoDisableConfig{
		Threshold:    5,
		Window:       2 * time.Minute,
		BackoffSteps: []time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute},
	}
	m := NewAutoDisableManager(cfg, parsers, fakeRepo, fakeLRU, discardLogger())
	m.now = func() time.Time { return now }
	return m, fakeRepo, fakeLRU
}

func TestAutoDisable_BelowThreshold_NoTransition(t *testing.T) {
	now := time.Now()
	m, fakeRepo, fakeLRU := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// 4 erros — abaixo do threshold (5). NÃO transita.
	for i := 0; i < 4; i++ {
		if err := m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`rate limited`)); err != nil {
			t.Fatalf("RecordError[%d]: %v", i, err)
		}
	}
	if fakeRepo.transitions != 0 {
		t.Errorf("transitions = %d, want 0 (below threshold)", fakeRepo.transitions)
	}
	if fakeLRU.disabled[key] {
		t.Error("LRU should NOT be notified (not disabled)")
	}
}

func TestAutoDisable_AtThreshold_TriggersTransition(t *testing.T) {
	now := time.Now()
	m, fakeRepo, fakeLRU := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// 5 erros dentro da janela → transita.
	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`rate limited`))
	}
	if fakeRepo.transitions != 1 {
		t.Errorf("transitions = %d, want 1", fakeRepo.transitions)
	}
	if !fakeLRU.disabled[key] {
		t.Error("LRU should be notified of disable")
	}
}

func TestAutoDisable_ParsesDateFromErrorBody(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	futureDate := now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	body := []byte(`rate limit exceeded; retry after ` + futureDate)

	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, body)
	}

	if fakeRepo.lastReason != domain.ReasonQuotaExceeded {
		t.Errorf("reason = %q, want quota_exceeded", fakeRepo.lastReason)
	}
	// disabledUntil deve casar com futureDate (com tolerância de 1s).
	if d := fakeRepo.lastDisabledUntil.Sub(now); d < 1*time.Hour || d > 3*time.Hour {
		t.Errorf("disabledUntil delta = %v, want ~2h", d)
	}
}

func TestAutoDisable_ParseFails_UsesBackoff(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// Body sem data reconhecível → backoff crescente.
	body := []byte(`something went wrong`)

	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, body)
	}

	if fakeRepo.lastReason != domain.ReasonParseFailedRetry {
		t.Errorf("reason = %q, want parse_failed_retry", fakeRepo.lastReason)
	}
	// Primeiro disable → BackoffSteps[0] = 1min.
	if d := fakeRepo.lastDisabledUntil.Sub(now); d < 50*time.Second || d > 70*time.Second {
		t.Errorf("backoff delta = %v, want ~1min", d)
	}
}

func TestAutoDisable_BackoffGrowsAcrossCycles(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// Ciclo 1: 5 erros → disable com backoff[0]=1min.
	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}
	if d := fakeRepo.lastDisabledUntil.Sub(now); d > 70*time.Second {
		t.Errorf("ciclo 1 delta = %v, want ~1min", d)
	}

	// Ciclo 2: mais 5 erros → disable com backoff[1]=5min.
	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}
	if d := fakeRepo.lastDisabledUntil.Sub(now); d < 4*time.Minute || d > 6*time.Minute {
		t.Errorf("ciclo 2 delta = %v, want ~5min", d)
	}
}

func TestAutoDisable_ResetCounterOnSuccess(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// 4 erros (abaixo do threshold).
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}
	// Sucesso reseta contador.
	m.ResetCounter(org, key)
	// Mais 4 erros — total acumulado seria 8 mas reset zerou → não atinge 5.
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}
	if fakeRepo.transitions != 0 {
		t.Errorf("transitions = %d, want 0 (counter reset)", fakeRepo.transitions)
	}
}

func TestAutoDisable_WindowExpiryResets(t *testing.T) {
	// Testa que contagem zera após janela expirar.
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	// 4 erros.
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}

	// Avança o clock para depois da janela (3min > 2min).
	m.now = func() time.Time { return now.Add(3 * time.Minute) }

	// Mais 4 erros — total seria 8 mas janela resetou → 4. Não atinge 5.
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
	}
	if fakeRepo.transitions != 0 {
		t.Errorf("transitions = %d, want 0 (window reset)", fakeRepo.transitions)
	}
}

func TestAutoDisable_ConcurrentRecordErrors(t *testing.T) {
	// Garante thread-safety sob concorrência.
	now := time.Now()
	m, _, _ := newAutoDisableManagerForTest(t, now)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	var wg sync.WaitGroup
	const N = 50
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			_ = m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`))
		}()
	}
	wg.Wait()
	// Não deve panicar; transições ocorrem conforme contagem exceder threshold.
}

// =============================================================================
// Auditoria de transições (issue #19, RF-03).
// =============================================================================

// TestAutoDisable_AuditsTransitionWithUpstreamMessage valida que a transição
// para auto_disabled gera UM evento de auditoria com a camada do limite e a
// mensagem upstream sanitizada (amostra real do Z.ai).
func TestAutoDisable_AuditsTransitionWithUpstreamMessage(t *testing.T) {
	now := time.Now()
	m, _, _ := newAutoDisableManagerForTest(t, now)
	aud := &fakeAuditor{}
	m.SetTransitionAuditor(aud)
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	body := []byte(`{"error":{"code":"1308","message":"Limit of usage is reached for 40 requests in 5 hours, limit will be reset at ` +
		now.Add(2*time.Hour).UTC().Format(time.RFC3339) + `"}}`)
	for i := 0; i < 5; i++ {
		_ = m.RecordError(ctx, org, key, 1, "zai", 429, body)
	}

	if len(aud.events) != 1 {
		t.Fatalf("eventos de auditoria = %d, want 1", len(aud.events))
	}
	if aud.events[0] != AuditActionAutoDisable {
		t.Errorf("action = %q, want %q", aud.events[0], AuditActionAutoDisable)
	}
	meta := aud.metas[0]
	if meta["limit_layer"] != LimitLayerWindow5h {
		t.Errorf("limit_layer = %v, want %q", meta["limit_layer"], LimitLayerWindow5h)
	}
	msg, _ := meta["error_message"].(string)
	if msg == "" || len(msg) > 204 {
		t.Errorf("error_message inválido: %q (len=%d)", msg, len(msg))
	}
	if !strings.Contains(msg, `"code":"1308"`) {
		t.Errorf("error_message deveria conter a mensagem upstream sanitizada: %q", msg)
	}
}

// TestAutoDisable_AuditFailureDoesNotBreakTransition valida que falha do
// auditor é best-effort (a transição já persistida não é afetada).
func TestAutoDisable_AuditFailureDoesNotBreakTransition(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	m.SetTransitionAuditor(&fakeAuditor{failErr: context.DeadlineExceeded})
	ctx := context.Background()
	const org domain.OrganizationID = 1
	const key domain.ID = 100

	for i := 0; i < 5; i++ {
		if err := m.RecordError(ctx, org, key, 1, "deepseek", 429, []byte(`fail`)); err != nil {
			t.Fatalf("RecordError[%d]: %v", i, err)
		}
	}
	if fakeRepo.transitions != 1 {
		t.Errorf("transitions = %d, want 1 (audit failure não pode afetar a transição)", fakeRepo.transitions)
	}
}

// =============================================================================
// Cota mensal da assinatura (#72): recusa "monthly usage limit" do Kimi com
// data de renovação do plano → motivo quota_monthly ancorado na próxima
// renovação; sem a data → caminho de antes (espera progressiva) com a dica
// marcadora; demais recusas → a âncora nunca é lida.
// =============================================================================

// kimiMonthlyBody é o texto real da recusa de cota mensal do Kimi (#72): sem
// data parseável — a janela não aparece na API de uso, só no erro.
var kimiMonthlyBody = []byte(`{"error":{"message":"You've reached your monthly usage limit for this billing cycle. Your quota will reset in the next cycle."}}`)

// TestAutoDisable_MonthlyQuota_AnchorsToPlanRenewal: no limiar, com data de
// renovação cadastrada, a transição leva quota_monthly e a próxima renovação
// (futura, 00:00 UTC); a auditoria registra limit_layer monthly e
// disabled_until_source plan_renewal; o corretor pela leitura não é agendado;
// e a âncora só é lida nesse instante — nunca abaixo do limiar.
func TestAutoDisable_MonthlyQuota_AnchorsToPlanRenewal(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	m, fakeRepo, fakeLRU := newAutoDisableManagerForTest(t, now)
	renewal := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	fakeRepo.planRenewal = &renewal
	aud := &fakeAuditor{}
	m.SetTransitionAuditor(aud)
	resolver := &fakeQuotaResolver{reset: now.Add(2 * time.Hour), ok: true}
	adjuster := &fakeQuotaAdjuster{}
	m.SetQuotaUnlockCorrector(NewQuotaUnlockCorrector(resolver, adjuster, aud, discardLogger(),
		WithQuotaUnlockClock(func() time.Time { return now })))
	ctx := context.Background()

	// Abaixo do limiar nada acontece com a chave — e a âncora não é consultada.
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, testOrgID, testKey, 1, "kimi", 429, kimiMonthlyBody)
	}
	if n := fakeRepo.renewalCallCount(); n != 0 {
		t.Fatalf("âncora lida %d vez(es) abaixo do limiar, want 0", n)
	}

	_ = m.RecordError(ctx, testOrgID, testKey, 1, "kimi", 429, kimiMonthlyBody)

	if fakeRepo.transitions != 1 {
		t.Fatalf("transições = %d, want 1", fakeRepo.transitions)
	}
	if n := fakeRepo.renewalCallCount(); n != 1 {
		t.Errorf("âncora lida %d vez(es) no limiar, want exatamente 1", n)
	}
	if fakeRepo.lastReason != domain.ReasonQuotaMonthly {
		t.Errorf("reason = %q, want %q", fakeRepo.lastReason, domain.ReasonQuotaMonthly)
	}
	want := domain.NextPlanRenewal(renewal, now) // 20/12/2026 00:00 UTC
	if !fakeRepo.lastDisabledUntil.Equal(want) {
		t.Errorf("disabledUntil = %v, want a próxima renovação %v", fakeRepo.lastDisabledUntil, want)
	}
	if !fakeRepo.lastDisabledUntil.After(now) {
		t.Errorf("disabledUntil %v não é futura", fakeRepo.lastDisabledUntil)
	}
	if fakeRepo.lastHint == nil || *fakeRepo.lastHint != want.Format(time.RFC3339) {
		t.Errorf("hint = %v, want a data RFC3339 %q", fakeRepo.lastHint, want.Format(time.RFC3339))
	}
	if fakeRepo.lastErrorCount != 5 {
		t.Errorf("errorCount = %d, want 5", fakeRepo.lastErrorCount)
	}
	if !fakeLRU.disabled[testKey] {
		t.Error("LRU deveria ser notificado do disable")
	}

	if len(aud.events) != 1 || aud.events[0] != AuditActionAutoDisable {
		t.Fatalf("eventos = %v, want [%s]", aud.events, AuditActionAutoDisable)
	}
	for k, want := range map[string]any{
		"reason":                string(domain.ReasonQuotaMonthly),
		"limit_layer":           LimitLayerMonthly,
		"disabled_until_source": "plan_renewal",
		"disabled_until":        domain.NextPlanRenewal(renewal, now).Format(time.RFC3339),
		"trigger":               "auto_disable",
	} {
		if aud.metas[0][k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, aud.metas[0][k], want)
		}
	}
	// A correção pela leitura (RF-15) não é agendada: a leitura não vê a
	// cota mensal — só o evento da desativação existe.
	time.Sleep(20 * time.Millisecond)
	if resolver.callCount() != 0 || len(adjuster.all()) != 0 {
		t.Errorf("corretor acionado para quota_monthly: resoluções=%d ajustes=%d, want 0/0", resolver.callCount(), len(adjuster.all()))
	}
	events, _ := auditorSnapshot(aud)
	if len(events) != 1 {
		t.Errorf("eventos de auditoria = %v, want só a desativação", events)
	}
}

// TestAutoDisable_MonthlyQuota_NoRenewalDate_KeepsBackoffWithHint: sem a data
// de renovação — vazia ou com falha na leitura — vale o caminho de antes
// (parse_failed_retry + espera progressiva de 1 min), a dica vira o marcador
// de que falta a âncora, e a correção pela leitura segue agendada como sempre.
func TestAutoDisable_MonthlyQuota_NoRenewalDate_KeepsBackoffWithHint(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeKeyRepoPort)
	}{
		{"sem data", func(*fakeKeyRepoPort) {}},
		{"leitura da data falha", func(r *fakeKeyRepoPort) { r.renewalErr = errors.New("db down") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
			tc.setup(fakeRepo)
			aud := &fakeAuditor{}
			m.SetTransitionAuditor(aud)
			resolver := &fakeQuotaResolver{ok: false}
			m.SetQuotaUnlockCorrector(NewQuotaUnlockCorrector(resolver, &fakeQuotaAdjuster{}, aud, discardLogger()))

			for i := 0; i < 5; i++ {
				_ = m.RecordError(context.Background(), testOrgID, testKey, 1, "kimi", 429, kimiMonthlyBody)
			}
			if fakeRepo.transitions != 1 || fakeRepo.renewalCallCount() != 1 {
				t.Fatalf("transições/leituras da âncora = %d/%d, want 1/1", fakeRepo.transitions, fakeRepo.renewalCallCount())
			}
			if fakeRepo.lastReason != domain.ReasonParseFailedRetry {
				t.Errorf("reason = %q, want parse_failed_retry", fakeRepo.lastReason)
			}
			if d := fakeRepo.lastDisabledUntil.Sub(now); d < 50*time.Second || d > 70*time.Second {
				t.Errorf("espera progressiva = %v, want ~1min (BackoffSteps[0])", d)
			}
			if fakeRepo.lastHint == nil || *fakeRepo.lastHint != domain.HintMonthlyNoRenewal {
				t.Errorf("hint = %v, want o marcador %q", fakeRepo.lastHint, domain.HintMonthlyNoRenewal)
			}
			_, metas := auditorSnapshot(aud)
			if len(metas) != 1 {
				t.Fatalf("eventos = %d, want 1", len(metas))
			}
			if metas[0]["disabled_until_source"] != "backoff" || metas[0]["limit_layer"] != LimitLayerMonthly {
				t.Errorf("disabled_until_source/limit_layer = %v/%v, want backoff/%s", metas[0]["disabled_until_source"], metas[0]["limit_layer"], LimitLayerMonthly)
			}
			// O corretor pela leitura segue no caminho de sempre.
			deadline := time.Now().Add(time.Second)
			for resolver.callCount() == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if resolver.callCount() != 1 {
				t.Errorf("resolvedor chamado %d vez(es), want 1 (caminho de antes)", resolver.callCount())
			}
		})
	}
}

// TestAutoDisable_NonMonthly_NeverReadsPlanRenewal: a leitura da âncora é
// exclusiva da recusa mensal — um 429 sem texto de janela (espera
// progressiva) e um 1308 da Z.ai (data do texto do erro) seguem como antes e
// não tocam o repositório além da transição.
func TestAutoDisable_NonMonthly_NeverReadsPlanRenewal(t *testing.T) {
	now := time.Now()
	renewal := now.AddDate(0, 0, 5)
	cases := []struct {
		name       string
		slug       string
		body       []byte
		wantReason domain.KeyDisabledReason
	}{
		{"sem texto de janela → espera progressiva", "deepseek", []byte(`something went wrong`), domain.ReasonParseFailedRetry},
		{"Kimi 429 sem texto de janela → espera progressiva", "kimi", []byte(`something went wrong`), domain.ReasonParseFailedRetry},
		{"Z.ai 1308 com data no texto → quota_exceeded", "zai",
			[]byte(`{"error":{"code":"1308","message":"limit will be reset at ` + now.Add(time.Hour).UTC().Format(time.RFC3339) + `"}}`),
			domain.ReasonQuotaExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
			fakeRepo.planRenewal = &renewal
			for i := 0; i < 5; i++ {
				_ = m.RecordError(context.Background(), testOrgID, testKey, 1, tc.slug, 429, tc.body)
			}
			if fakeRepo.lastReason != tc.wantReason {
				t.Errorf("reason = %q, want %q", fakeRepo.lastReason, tc.wantReason)
			}
			if n := fakeRepo.renewalCallCount(); n != 0 {
				t.Errorf("âncora lida %d vez(es) numa recusa não mensal, want 0", n)
			}
		})
	}
}
