package routing

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Desbloqueio pela leitura da cota real (RF-15) — corretor + engate no
// AutoDisableManager, tudo com fakes (sem banco, sem rede).
// =============================================================================

const (
	testOrgID domain.OrganizationID = 1
	testKey   domain.ID             = 100
)

// fakeQuotaResolver implementa QuotaResetResolver.
type fakeQuotaResolver struct {
	mu          sync.Mutex
	calls       int
	gotKey      domain.ID
	gotOrg      domain.OrganizationID
	reset       time.Time
	ok          bool
	block       time.Duration // simula leitura lenta; respeita o contexto
	gate        chan struct{} // se não nil, espera o canal fechar (ou o contexto acabar)
	waitCtx     bool          // espera o contexto acabar e devolve false
	panicTimes  int           // panica nas primeiras N chamadas
	hasDeadline bool
}

func (f *fakeQuotaResolver) ResolveExhaustedReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (time.Time, bool) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.gotKey = keyID
	f.gotOrg = orgID
	_, f.hasDeadline = ctx.Deadline()
	f.mu.Unlock()

	if call <= f.panicTimes {
		panic("resolver exploded")
	}
	if f.block > 0 {
		select {
		case <-time.After(f.block):
		case <-ctx.Done():
			return time.Time{}, false
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return time.Time{}, false
		}
	}
	if f.waitCtx {
		<-ctx.Done()
		return time.Time{}, false
	}
	return f.reset, f.ok
}

func (f *fakeQuotaResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// adjustCall registra uma chamada ao QuotaAdjuster.
type adjustCall struct {
	orgID  domain.OrganizationID
	keyID  domain.ID
	reason domain.KeyDisabledReason
	until  time.Time
	hint   *string
}

// fakeQuotaAdjuster implementa QuotaAdjuster.
type fakeQuotaAdjuster struct {
	mu      sync.Mutex
	calls   []adjustCall
	err     error
	onCall  func()
	hintSet bool
}

func (f *fakeQuotaAdjuster) AdjustAutoDisabled(_ context.Context, orgID domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, disabledUntil time.Time, lastErrorHint *string) error {
	f.mu.Lock()
	f.calls = append(f.calls, adjustCall{orgID: orgID, keyID: keyID, reason: reason, until: disabledUntil, hint: lastErrorHint})
	hook := f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return f.err
}

func (f *fakeQuotaAdjuster) all() []adjustCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]adjustCall(nil), f.calls...)
}

// waitFor bloqueia até o sinal chegar ou o prazo estourar.
func waitFor(t *testing.T, ch <-chan struct{}, timeout time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timeout esperando sinal (%v)", timeout)
	}
}

// auditorSnapshot lê eventos e metas sob o lock do fake — a correção roda em
// uma goroutine de fundo, então ler direto disputaria com ela.
func auditorSnapshot(a *fakeAuditor) (events []string, metas []map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.events...), append([]map[string]any(nil), a.metas...)
}

// waitAuditorEvents espera o fake acumular n eventos (a auditoria do ajuste
// roda na goroutine de fundo, depois do ajuste) e devolve o snapshot.
func waitAuditorEvents(t *testing.T, a *fakeAuditor, n int) ([]string, []map[string]any) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		events, metas := auditorSnapshot(a)
		if len(events) >= n {
			return events, metas
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout esperando %d eventos de auditoria (há %d)", n, len(events))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// syncBuffer é um buffer de log protegido por mutex: o corretor loga a partir
// da goroutine de fundo e o teste lê.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// unlockFixture reúne o corretor e seus fakes com relógio fixo.
type unlockFixture struct {
	now       time.Time
	resolver  *fakeQuotaResolver
	adjuster  *fakeQuotaAdjuster
	auditor   *fakeAuditor
	logs      *syncBuffer
	corrector *QuotaUnlockCorrector
}

func newUnlockFixture(t *testing.T, opts ...QuotaUnlockOption) *unlockFixture {
	t.Helper()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	fx := &unlockFixture{
		now:      now,
		resolver: &fakeQuotaResolver{},
		adjuster: &fakeQuotaAdjuster{},
		auditor:  &fakeAuditor{},
		logs:     &syncBuffer{},
	}
	all := append([]QuotaUnlockOption{WithQuotaUnlockClock(func() time.Time { return fx.now })}, opts...)
	// Nível Debug: os caminhos de "nada a fazer" só deixam rastro em Debug.
	fx.corrector = NewQuotaUnlockCorrector(fx.resolver, fx.adjuster, fx.auditor,
		slog.New(slog.NewTextHandler(fx.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), all...)
	return fx
}

// setExhausted configura o resolvedor para devolver uma janela esgotada.
func (fx *unlockFixture) setExhausted(reset time.Time) {
	fx.resolver.reset = reset
	fx.resolver.ok = true
}

// -----------------------------------------------------------------------------
// ResolveNow — decisão e efeitos.
// -----------------------------------------------------------------------------

// TestQuotaUnlock_ResolveNow_AdjustsToRealReset: janela esgotada com renovação
// futura → AdjustAutoDisabled(quota_exceeded, exatamente essa data, dica = data
// RFC3339 UTC) e UM evento de auditoria com datas anterior/nova, camada do
// limite e trigger quota_api.
func TestQuotaUnlock_ResolveNow_AdjustsToRealReset(t *testing.T) {
	fx := newUnlockFixture(t)
	reset := fx.now.Add(2 * time.Hour)
	fx.setExhausted(reset)
	previous := fx.now.Add(time.Minute)

	got, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, previous, domain.ReasonParseFailedRetry, LimitLayerWindow5h)
	if !ok {
		t.Fatalf("ok = false, want true")
	}
	if !got.Equal(reset) {
		t.Errorf("reset devolvido = %v, want %v", got, reset)
	}

	calls := fx.adjuster.all()
	if len(calls) != 1 {
		t.Fatalf("ajustes = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.reason != domain.ReasonQuotaExceeded {
		t.Errorf("reason = %q, want quota_exceeded", c.reason)
	}
	if !c.until.Equal(reset) || c.until.Location() != time.UTC {
		t.Errorf("until = %v (%s), want %v em UTC", c.until, c.until.Location(), reset)
	}
	if c.hint == nil || *c.hint != reset.Format(time.RFC3339) {
		t.Errorf("hint = %v, want %q", c.hint, reset.Format(time.RFC3339))
	}
	if c.orgID != testOrgID || c.keyID != testKey {
		t.Errorf("ajuste para org=%d key=%d, want org=%d key=%d", c.orgID, c.keyID, testOrgID, testKey)
	}

	// Auditoria: evento próprio com as duas datas, camada e origem.
	if len(fx.auditor.events) != 1 || fx.auditor.events[0] != AuditActionQuotaAdjust {
		t.Fatalf("eventos = %v, want [%s]", fx.auditor.events, AuditActionQuotaAdjust)
	}
	if AuditActionQuotaAdjust != "provider_key.quota_adjust" {
		t.Errorf("action = %q, want provider_key.quota_adjust", AuditActionQuotaAdjust)
	}
	meta := fx.auditor.metas[0]
	if meta["trigger"] != "quota_api" {
		t.Errorf("trigger = %v, want quota_api", meta["trigger"])
	}
	if meta["previous_disabled_until"] != previous.Format(time.RFC3339) {
		t.Errorf("previous_disabled_until = %v, want %v", meta["previous_disabled_until"], previous.Format(time.RFC3339))
	}
	if meta["disabled_until"] != reset.Format(time.RFC3339) {
		t.Errorf("disabled_until = %v, want %v", meta["disabled_until"], reset.Format(time.RFC3339))
	}
	if meta["limit_layer"] != LimitLayerWindow5h {
		t.Errorf("limit_layer = %v, want %q", meta["limit_layer"], LimitLayerWindow5h)
	}
	if meta["reason"] != string(domain.ReasonQuotaExceeded) || meta["previous_reason"] != string(domain.ReasonParseFailedRetry) {
		t.Errorf("reason/previous_reason = %v/%v", meta["reason"], meta["previous_reason"])
	}

	// Um log Info com key_id; nenhuma chave/segredo.
	if !strings.Contains(fx.logs.String(), "disabled_until adjusted") || !strings.Contains(fx.logs.String(), "key_id=100") {
		t.Errorf("log esperado com key_id: %s", fx.logs.String())
	}
	if fx.resolver.callCount() != 1 || fx.resolver.gotKey != testKey || fx.resolver.gotOrg != testOrgID {
		t.Errorf("resolvedor chamado %d vez(es) para key=%d org=%d", fx.resolver.callCount(), fx.resolver.gotKey, fx.resolver.gotOrg)
	}
	if !fx.resolver.hasDeadline {
		t.Error("o contexto do resolvedor deveria ter prazo (timeout)")
	}
}

// TestQuotaUnlock_ResolveNow_LatestResetWins: duas leituras com renovações
// diferentes → a mais tardia é a que fica gravada.
func TestQuotaUnlock_ResolveNow_LatestResetWins(t *testing.T) {
	fx := newUnlockFixture(t)
	previous := fx.now.Add(time.Minute)

	first := fx.now.Add(2 * time.Hour)
	fx.setExhausted(first)
	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, previous, domain.ReasonParseFailedRetry, LimitLayerWindow5h); !ok {
		t.Fatal("primeiro ajuste não aconteceu")
	}
	latest := fx.now.Add(48 * time.Hour)
	fx.setExhausted(latest)
	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, first, domain.ReasonQuotaExceeded, LimitLayerWindow5h); !ok {
		t.Fatal("segundo ajuste não aconteceu")
	}

	calls := fx.adjuster.all()
	if len(calls) != 2 {
		t.Fatalf("ajustes = %d, want 2", len(calls))
	}
	if !calls[1].until.Equal(latest) {
		t.Errorf("último ajuste = %v, want a renovação mais tardia %v", calls[1].until, latest)
	}
	if fx.auditor.metas[1]["previous_disabled_until"] != first.Format(time.RFC3339) {
		t.Errorf("previous do 2º evento = %v, want %v", fx.auditor.metas[1]["previous_disabled_until"], first.Format(time.RFC3339))
	}
}

// TestQuotaUnlock_ResolveNow_IdenticalDecision_NoWrite: mesma data e mesmo
// motivo → nada a corrigir; devolve (data, true) sem ajuste nem auditoria.
func TestQuotaUnlock_ResolveNow_IdenticalDecision_NoWrite(t *testing.T) {
	fx := newUnlockFixture(t)
	reset := fx.now.Add(2 * time.Hour)
	fx.setExhausted(reset)

	got, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, reset.In(time.FixedZone("local", -3*3600)), domain.ReasonQuotaExceeded, LimitLayerWeekly)
	if !ok || !got.Equal(reset) {
		t.Fatalf("got (%v, %v), want (%v, true)", got, ok, reset)
	}
	if len(fx.adjuster.all()) != 0 || len(fx.auditor.events) != 0 {
		t.Errorf("decisão idêntica não deveria gravar nem auditar: ajustes=%d eventos=%d", len(fx.adjuster.all()), len(fx.auditor.events))
	}
}

// TestQuotaUnlock_ResolveNow_ParseFailedBecomesQuotaExceeded: a espera
// progressiva gravou parse_failed_retry; a leitura confirma a janela esgotada
// → motivo vira quota_exceeded com a renovação real.
func TestQuotaUnlock_ResolveNow_ParseFailedBecomesQuotaExceeded(t *testing.T) {
	fx := newUnlockFixture(t)
	reset := fx.now.Add(6 * time.Hour)
	fx.setExhausted(reset)

	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(5*time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther); !ok {
		t.Fatal("ok = false, want true")
	}
	calls := fx.adjuster.all()
	if len(calls) != 1 || calls[0].reason != domain.ReasonQuotaExceeded || !calls[0].until.Equal(reset) {
		t.Fatalf("ajustes = %+v, want 1 ajuste quota_exceeded em %v", calls, reset)
	}
}

// TestQuotaUnlock_ResolveNow_NoExhaustedWindow_NoAdjustment: o resolvedor não
// encontra janela esgotada (ou a leitura falhou) → a decisão provisória fica.
func TestQuotaUnlock_ResolveNow_NoExhaustedWindow_NoAdjustment(t *testing.T) {
	fx := newUnlockFixture(t)
	fx.resolver.ok = false

	got, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	if ok || !got.IsZero() {
		t.Fatalf("got (%v, %v), want (zero, false)", got, ok)
	}
	if len(fx.adjuster.all()) != 0 || len(fx.auditor.events) != 0 {
		t.Error("sem janela esgotada não deveria ajustar nem auditar")
	}
	if !strings.Contains(fx.logs.String(), "no exhausted window") {
		t.Errorf("esperava log de depuração da ausência de janela: %s", fx.logs.String())
	}
}

// TestQuotaUnlock_ResolveNow_ResetOutOfRange_Ignored: data no passado ou além
// do teto → ignorada, nada muda.
func TestQuotaUnlock_ResolveNow_ResetOutOfRange_Ignored(t *testing.T) {
	cases := []struct {
		name  string
		reset time.Time
	}{
		{"passado", time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)},
		{"agora", time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)},
		{"alem_do_teto", time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Add(35*24*time.Hour + time.Minute)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newUnlockFixture(t)
			fx.setExhausted(tc.reset)
			if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
				t.Fatalf("reset %v deveria ser ignorado", tc.reset)
			}
			if len(fx.adjuster.all()) != 0 || len(fx.auditor.events) != 0 {
				t.Error("data fora da faixa não deveria ajustar nem auditar")
			}
			if !strings.Contains(fx.logs.String(), "out of range") {
				t.Errorf("esperava log de data fora da faixa: %s", fx.logs.String())
			}
		})
	}
}

// TestQuotaUnlock_ResolveNow_MaxAheadOption: o teto é configurável — exatamente
// no limite é aceito, um segundo a mais é recusado.
func TestQuotaUnlock_ResolveNow_MaxAheadOption(t *testing.T) {
	fx := newUnlockFixture(t, WithQuotaUnlockMaxAhead(time.Hour))
	previous := fx.now.Add(time.Minute)

	fx.setExhausted(fx.now.Add(time.Hour))
	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, previous, domain.ReasonParseFailedRetry, LimitLayerOther); !ok {
		t.Error("reset exatamente no teto deveria ser aceito")
	}
	fx.setExhausted(fx.now.Add(time.Hour + time.Second))
	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, previous, domain.ReasonQuotaExceeded, LimitLayerOther); ok {
		t.Error("reset um segundo além do teto deveria ser recusado")
	}
	if len(fx.adjuster.all()) != 1 {
		t.Errorf("ajustes = %d, want 1", len(fx.adjuster.all()))
	}
}

// TestQuotaUnlock_ResolveNow_AdjusterError_NotPropagated: erro do ajustador é
// logado, não vira erro para o caller e não gera evento de auditoria.
func TestQuotaUnlock_ResolveNow_AdjusterError_NotPropagated(t *testing.T) {
	fx := newUnlockFixture(t)
	fx.setExhausted(fx.now.Add(time.Hour))
	fx.adjuster.err = errors.New("db down")

	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
		t.Fatal("ok = true com ajustador em falha, want false")
	}
	if len(fx.auditor.events) != 0 {
		t.Errorf("ajuste falho não deveria auditar: %v", fx.auditor.events)
	}
	if !strings.Contains(fx.logs.String(), "adjust failed") || !strings.Contains(fx.logs.String(), "level=WARN") {
		t.Errorf("esperava Warn do ajuste falho: %s", fx.logs.String())
	}
}

// TestQuotaUnlock_ResolveNow_AuditFailure_StillApplied: auditor falho é
// best-effort — o ajuste já aplicado continua valendo.
func TestQuotaUnlock_ResolveNow_AuditFailure_StillApplied(t *testing.T) {
	fx := newUnlockFixture(t)
	fx.setExhausted(fx.now.Add(time.Hour))
	fx.auditor.failErr = context.DeadlineExceeded

	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther); !ok {
		t.Fatal("falha de auditoria não pode desfazer o ajuste")
	}
	if len(fx.adjuster.all()) != 1 {
		t.Errorf("ajustes = %d, want 1", len(fx.adjuster.all()))
	}
	if !strings.Contains(fx.logs.String(), "audit append failed") {
		t.Errorf("esperava Warn da auditoria: %s", fx.logs.String())
	}
}

// TestQuotaUnlock_ResolveNow_TimeoutExceeded_NoAdjustment: leitura que não
// termina dentro do timeout é cancelada e nada muda.
func TestQuotaUnlock_ResolveNow_TimeoutExceeded_NoAdjustment(t *testing.T) {
	fx := newUnlockFixture(t, WithQuotaUnlockTimeout(50*time.Millisecond))
	fx.resolver.waitCtx = true

	start := time.Now()
	if _, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
		t.Fatal("ok = true com leitura estourando o timeout, want false")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("ResolveNow deveria respeitar o timeout, levou %v", time.Since(start))
	}
	if len(fx.adjuster.all()) != 0 {
		t.Error("leitura cancelada não deveria ajustar")
	}
}

// -----------------------------------------------------------------------------
// Schedule — nunca bloqueia, nunca entra em pânico.
// -----------------------------------------------------------------------------

// TestQuotaUnlock_SlowResolverDoesNotBlockRecordError: leitor que bloqueia 5s
// → RecordError retorna em muito menos de 1s com a decisão provisória (backoff)
// gravada, e o ajuste pela leitura chega depois.
func TestQuotaUnlock_SlowResolverDoesNotBlockRecordError(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	adjusted := make(chan struct{}, 1)
	resolver := &fakeQuotaResolver{reset: now.Add(2 * time.Hour), ok: true, block: 5 * time.Second}
	adjuster := &fakeQuotaAdjuster{onCall: func() {
		select {
		case adjusted <- struct{}{}:
		default:
		}
	}}
	m.SetQuotaUnlockCorrector(NewQuotaUnlockCorrector(resolver, adjuster, &fakeAuditor{}, discardLogger(),
		WithQuotaUnlockTimeout(10*time.Second)))

	ctx := context.Background()
	for i := 0; i < 4; i++ {
		_ = m.RecordError(ctx, testOrgID, testKey, 1, "deepseek", 429, []byte(`fail`))
	}
	start := time.Now()
	if err := m.RecordError(ctx, testOrgID, testKey, 1, "deepseek", 429, []byte(`fail`)); err != nil {
		t.Fatalf("RecordError: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("RecordError levou %v com leitor de 5s — o request não pode esperar a leitura", elapsed)
	}
	// A decisão provisória (espera progressiva de 1min) ficou valendo.
	if fakeRepo.lastReason != domain.ReasonParseFailedRetry {
		t.Errorf("motivo provisório = %q, want parse_failed_retry", fakeRepo.lastReason)
	}
	if d := fakeRepo.lastDisabledUntil.Sub(now); d < 50*time.Second || d > 70*time.Second {
		t.Errorf("data provisória delta = %v, want ~1min", d)
	}
	if len(adjuster.all()) != 0 {
		t.Errorf("o ajuste não deveria ter chegado antes da leitura terminar")
	}

	// O ajuste chega depois da leitura — com a renovação real e quota_exceeded.
	waitFor(t, adjusted, 8*time.Second) // a leitura simulada leva 5s
	calls := adjuster.all()
	if len(calls) != 1 {
		t.Fatalf("ajustes = %d, want 1", len(calls))
	}
	if calls[0].reason != domain.ReasonQuotaExceeded || !calls[0].until.Equal(resolver.reset) {
		t.Errorf("ajuste = %+v, want quota_exceeded em %v", calls[0], resolver.reset)
	}
}

// TestQuotaUnlock_Schedule_SlotsFull_ReturnsImmediately: semáforo cheio →
// Schedule retorna na hora, não agenda nada e não entra em pânico.
func TestQuotaUnlock_Schedule_SlotsFull_ReturnsImmediately(t *testing.T) {
	fx := newUnlockFixture(t, WithQuotaUnlockSlots(1), WithQuotaUnlockTimeout(10*time.Second))
	fx.setExhausted(fx.now.Add(time.Hour))
	// A primeira resolução fica presa no portão segurando o único slot — o
	// slot é tomado de forma síncrona, então a segunda chamada já o vê cheio.
	fx.resolver.gate = make(chan struct{})

	fx.corrector.Schedule(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	start := time.Now()
	fx.corrector.Schedule(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Schedule levou %v com semáforo cheio — deveria retornar imediatamente", elapsed)
	}
	if !strings.Contains(fx.logs.String(), "slots full") {
		t.Errorf("esperava log de depuração do semáforo cheio: %s", fx.logs.String())
	}

	// Libera a primeira resolução e confirma que só UMA passou pelo resolvedor.
	close(fx.resolver.gate)
	deadline := time.Now().Add(3 * time.Second)
	for len(fx.adjuster.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := fx.resolver.callCount(); n != 1 {
		t.Errorf("resolvedor chamado %d vezes, want 1 (segunda chamada pulada)", n)
	}
	if len(fx.adjuster.all()) != 1 {
		t.Errorf("ajustes = %d, want 1", len(fx.adjuster.all()))
	}
}

// TestQuotaUnlock_Schedule_RecoversPanic_AndFreesSlot: pânico dentro do
// resolvedor não derruba o processo, é logado em Error e libera o slot.
func TestQuotaUnlock_Schedule_RecoversPanic_AndFreesSlot(t *testing.T) {
	fx := newUnlockFixture(t, WithQuotaUnlockSlots(1))
	fx.setExhausted(fx.now.Add(time.Hour))
	fx.resolver.panicTimes = 1

	fx.corrector.Schedule(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(fx.logs.String(), "panicked") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	logs := fx.logs.String()
	if !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "key_id=100") {
		t.Fatalf("esperava log de erro do pânico com key_id: %s", logs)
	}
	if len(fx.adjuster.all()) != 0 {
		t.Error("pânico no resolvedor não deveria ajustar nada")
	}

	// Com slots=1, a segunda resolução só passa se o slot foi liberado.
	fx.corrector.Schedule(context.Background(), testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	deadline = time.Now().Add(3 * time.Second)
	for len(fx.adjuster.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fx.resolver.callCount() != 2 || len(fx.adjuster.all()) != 1 {
		t.Errorf("resolvedor=%d ajustes=%d, want 2 e 1 (slot liberado após o pânico)", fx.resolver.callCount(), len(fx.adjuster.all()))
	}
}

// TestQuotaUnlock_Schedule_SurvivesParentCancellation: o contexto do request
// pode ser cancelado logo após a desativação — a resolução de fundo continua.
func TestQuotaUnlock_Schedule_SurvivesParentCancellation(t *testing.T) {
	fx := newUnlockFixture(t)
	fx.setExhausted(fx.now.Add(time.Hour))
	adjusted := make(chan struct{}, 1)
	fx.adjuster.onCall = func() { adjusted <- struct{}{} }

	parent, cancel := context.WithCancel(context.Background())
	fx.corrector.Schedule(parent, testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	cancel()

	waitFor(t, adjusted, 3*time.Second)
	if len(fx.adjuster.all()) != 1 {
		t.Errorf("ajustes = %d, want 1", len(fx.adjuster.all()))
	}
}

// TestQuotaUnlock_Schedule_NilParentContext_NoPanic: ctx nil não derruba nada.
func TestQuotaUnlock_Schedule_NilParentContext_NoPanic(t *testing.T) {
	fx := newUnlockFixture(t)
	fx.setExhausted(fx.now.Add(time.Hour))
	adjusted := make(chan struct{}, 1)
	fx.adjuster.onCall = func() { adjusted <- struct{}{} }

	fx.corrector.Schedule(nil, testOrgID, testKey, fx.now.Add(time.Minute), domain.ReasonParseFailedRetry, LimitLayerOther)
	waitFor(t, adjusted, 3*time.Second)
}

// TestQuotaUnlock_NilDependencies_Noop: corretor nil, sem resolvedor ou sem
// ajustador → nada acontece, nenhum pânico.
func TestQuotaUnlock_NilDependencies_Noop(t *testing.T) {
	var nilCorrector *QuotaUnlockCorrector
	nilCorrector.Schedule(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther)
	if _, ok := nilCorrector.ResolveNow(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
		t.Error("corretor nil deveria devolver ok=false")
	}

	adjuster := &fakeQuotaAdjuster{}
	noResolver := NewQuotaUnlockCorrector(nil, adjuster, nil, nil) // logger nil → descarte
	noResolver.Schedule(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther)
	if _, ok := noResolver.ResolveNow(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
		t.Error("sem resolvedor deveria devolver ok=false")
	}

	resolver := &fakeQuotaResolver{reset: time.Now().Add(time.Hour), ok: true}
	noAdjuster := NewQuotaUnlockCorrector(resolver, nil, nil, discardLogger())
	noAdjuster.Schedule(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther)
	if _, ok := noAdjuster.ResolveNow(context.Background(), testOrgID, testKey, time.Now(), domain.ReasonParseFailedRetry, LimitLayerOther); ok {
		t.Error("sem ajustador deveria devolver ok=false")
	}

	time.Sleep(20 * time.Millisecond)
	if len(adjuster.all()) != 0 || resolver.callCount() != 0 {
		t.Errorf("sem dependências nada deveria rodar: ajustes=%d resoluções=%d", len(adjuster.all()), resolver.callCount())
	}
}

// TestQuotaUnlock_OptionsDefaults: defaults e valores não positivos.
func TestQuotaUnlock_OptionsDefaults(t *testing.T) {
	c := NewQuotaUnlockCorrector(nil, nil, nil, discardLogger(),
		WithQuotaUnlockTimeout(0), WithQuotaUnlockSlots(-1), WithQuotaUnlockMaxAhead(0), WithQuotaUnlockClock(nil))
	if c.timeout != 8*time.Second {
		t.Errorf("timeout = %v, want 8s", c.timeout)
	}
	if c.maxAhead != 35*24*time.Hour {
		t.Errorf("maxAhead = %v, want 35d", c.maxAhead)
	}
	if cap(c.slots) != 16 {
		t.Errorf("slots = %d, want 16", cap(c.slots))
	}
	if c.now == nil {
		t.Error("relógio default deveria ser time.Now")
	}
	custom := NewQuotaUnlockCorrector(nil, nil, nil, discardLogger(),
		WithQuotaUnlockSlots(3), WithQuotaUnlockClock(func() time.Time { return time.Time{} }))
	if cap(custom.slots) != 3 {
		t.Errorf("slots = %d, want 3", cap(custom.slots))
	}
	if !custom.now().IsZero() {
		t.Error("relógio injetado não foi usado")
	}
}

// -----------------------------------------------------------------------------
// Engate no AutoDisableManager.RecordError.
// -----------------------------------------------------------------------------

// TestAutoDisable_Audit_DisabledUntilSource: o evento da desativação leva a
// fonte da data — error_text quando veio do parser, backoff quando veio da
// espera progressiva.
func TestAutoDisable_Audit_DisabledUntilSource(t *testing.T) {
	cases := []struct {
		name   string
		body   func(now time.Time) []byte
		want   string
		reason domain.KeyDisabledReason
	}{
		{
			name: "error_text",
			body: func(now time.Time) []byte {
				return []byte(`rate limit exceeded; retry after ` + now.Add(2*time.Hour).UTC().Format(time.RFC3339))
			},
			want:   "error_text",
			reason: domain.ReasonQuotaExceeded,
		},
		{
			name:   "backoff",
			body:   func(time.Time) []byte { return []byte(`something went wrong`) },
			want:   "backoff",
			reason: domain.ReasonParseFailedRetry,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			m, _, _ := newAutoDisableManagerForTest(t, now)
			aud := &fakeAuditor{}
			m.SetTransitionAuditor(aud)
			for i := 0; i < 5; i++ {
				_ = m.RecordError(context.Background(), testOrgID, testKey, 1, "deepseek", 429, tc.body(now))
			}
			if len(aud.metas) != 1 {
				t.Fatalf("eventos = %d, want 1", len(aud.metas))
			}
			meta := aud.metas[0]
			if meta["disabled_until_source"] != tc.want {
				t.Errorf("disabled_until_source = %v, want %q", meta["disabled_until_source"], tc.want)
			}
			if meta["reason"] != string(tc.reason) || meta["trigger"] != "auto_disable" {
				t.Errorf("reason/trigger = %v/%v", meta["reason"], meta["trigger"])
			}
			if meta["disabled_until"] == "" {
				t.Error("disabled_until deveria seguir presente no evento")
			}
		})
	}
}

// TestAutoDisable_CASWon_TriggersQuotaUnlock: a transição que vence o CAS
// dispara a correção em segundo plano; o evento de ajuste leva a camada do
// limite classificada do erro.
func TestAutoDisable_CASWon_TriggersQuotaUnlock(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	adjusted := make(chan struct{}, 1)
	resolver := &fakeQuotaResolver{reset: now.Add(3 * time.Hour), ok: true}
	adjuster := &fakeQuotaAdjuster{onCall: func() { adjusted <- struct{}{} }}
	aud := &fakeAuditor{}
	m.SetTransitionAuditor(aud)
	m.SetQuotaUnlockCorrector(NewQuotaUnlockCorrector(resolver, adjuster, aud, discardLogger(), WithQuotaUnlockClock(func() time.Time { return now })))

	// 4 erros abaixo do threshold: nada é agendado.
	for i := 0; i < 4; i++ {
		_ = m.RecordError(context.Background(), testOrgID, testKey, 1, "zai", 429, []byte(`{"code":"1308"}`))
	}
	time.Sleep(20 * time.Millisecond)
	if resolver.callCount() != 0 {
		t.Fatalf("resolvedor chamado %d vezes abaixo do threshold, want 0", resolver.callCount())
	}

	// 5º erro: desativação (texto com data → quota_exceeded) + agendamento.
	body := []byte(`{"error":{"code":"1308","message":"limit will be reset at ` + now.Add(time.Hour).UTC().Format(time.RFC3339) + `"}}`)
	_ = m.RecordError(context.Background(), testOrgID, testKey, 1, "zai", 429, body)
	if fakeRepo.transitions != 1 {
		t.Fatalf("transições = %d, want 1", fakeRepo.transitions)
	}
	waitFor(t, adjusted, 3*time.Second)

	calls := adjuster.all()
	if len(calls) != 1 || !calls[0].until.Equal(resolver.reset) {
		t.Fatalf("ajustes = %+v, want 1 ajuste para %v", calls, resolver.reset)
	}
	// Dois eventos: a desativação (texto do erro) e o ajuste pela leitura.
	events, metas := waitAuditorEvents(t, aud, 2)
	if len(events) != 2 || events[0] != AuditActionAutoDisable || events[1] != AuditActionQuotaAdjust {
		t.Fatalf("eventos = %v, want [%s %s]", events, AuditActionAutoDisable, AuditActionQuotaAdjust)
	}
	if metas[1]["limit_layer"] != LimitLayerWeekly {
		t.Errorf("limit_layer do ajuste = %v, want %q (1308 sem unidade → weekly)", metas[1]["limit_layer"], LimitLayerWeekly)
	}
	if metas[1]["previous_disabled_until"] != fakeRepo.lastDisabledUntil.UTC().Format(time.RFC3339) {
		t.Errorf("previous do ajuste = %v, want a data provisória gravada %v", metas[1]["previous_disabled_until"], fakeRepo.lastDisabledUntil)
	}
}

// TestAutoDisable_CASLost_NoUnlockScheduled: transição que perde o CAS não
// dispara correção alguma (não há data nossa para corrigir).
func TestAutoDisable_CASLost_NoUnlockScheduled(t *testing.T) {
	now := time.Now()
	m, fakeRepo, _ := newAutoDisableManagerForTest(t, now)
	fakeRepo.returnErr = errors.New("postgres: optimistic/concurrency conflict")
	resolver := &fakeQuotaResolver{reset: now.Add(time.Hour), ok: true}
	m.SetQuotaUnlockCorrector(NewQuotaUnlockCorrector(resolver, &fakeQuotaAdjuster{}, &fakeAuditor{}, discardLogger()))

	for i := 0; i < 5; i++ {
		_ = m.RecordError(context.Background(), testOrgID, testKey, 1, "deepseek", 429, []byte(`fail`))
	}
	time.Sleep(20 * time.Millisecond)
	if resolver.callCount() != 0 {
		t.Errorf("resolvedor chamado %d vezes com CAS perdido, want 0", resolver.callCount())
	}
}

// TestAutoDisable_WithoutCorrector_Unchanged: sem corretor o fluxo síncrono é
// exatamente o de antes (nem resolve nem ajusta).
func TestAutoDisable_WithoutCorrector_Unchanged(t *testing.T) {
	now := time.Now()
	m, fakeRepo, fakeLRU := newAutoDisableManagerForTest(t, now)
	for i := 0; i < 5; i++ {
		if err := m.RecordError(context.Background(), testOrgID, testKey, 1, "deepseek", 429, []byte(`fail`)); err != nil {
			t.Fatalf("RecordError[%d]: %v", i, err)
		}
	}
	if fakeRepo.transitions != 1 || !fakeLRU.disabled[testKey] {
		t.Errorf("transições=%d lru_disabled=%v, want 1 e true", fakeRepo.transitions, fakeLRU.disabled[testKey])
	}
}

// TestQuotaUnlock_SkipsQuotaMonthly: a desativação por cota mensal da
// assinatura (#72) não é corrigida pela leitura — nem agendada (Schedule não
// ocupa slot nem aciona o resolvedor), nem resolvida (ResolveNow devolve
// (zero, false) sem consultar o resolvedor) — mesmo com uma janela esgotada
// na leitura: ela só diria respeito a 5h/7d, e a data da mensal já é a
// renovação do plano.
func TestQuotaUnlock_SkipsQuotaMonthly(t *testing.T) {
	fx := newUnlockFixture(t, WithQuotaUnlockSlots(1))
	fx.setExhausted(fx.now.Add(time.Hour))
	until := fx.now.Add(20 * 24 * time.Hour)

	fx.corrector.Schedule(context.Background(), testOrgID, testKey, until, domain.ReasonQuotaMonthly, LimitLayerMonthly)
	time.Sleep(20 * time.Millisecond)
	if fx.resolver.callCount() != 0 || len(fx.adjuster.all()) != 0 {
		t.Errorf("Schedule para quota_monthly acionou o corretor: resoluções=%d ajustes=%d, want 0/0", fx.resolver.callCount(), len(fx.adjuster.all()))
	}

	got, ok := fx.corrector.ResolveNow(context.Background(), testOrgID, testKey, until, domain.ReasonQuotaMonthly, LimitLayerMonthly)
	if ok || !got.IsZero() {
		t.Errorf("ResolveNow para quota_monthly = (%v, %v), want (zero, false)", got, ok)
	}
	if fx.resolver.callCount() != 0 || len(fx.adjuster.all()) != 0 || len(fx.auditor.events) != 0 {
		t.Errorf("corretor tocou dependências para quota_monthly: resoluções=%d ajustes=%d eventos=%v",
			fx.resolver.callCount(), len(fx.adjuster.all()), fx.auditor.events)
	}
	if n := strings.Count(fx.logs.String(), "monthly plan quota"); n != 2 {
		t.Errorf("esperava um log de depuração por chamada (Schedule e ResolveNow); logs:\n%s", fx.logs.String())
	}

	// O slot não foi tomado pelo motivo pulado: a próxima chamada legítima
	// passa com slots=1.
	fx.corrector.Schedule(context.Background(), testOrgID, testKey, until, domain.ReasonQuotaExceeded, LimitLayerWeekly)
	deadline := time.Now().Add(3 * time.Second)
	for len(fx.adjuster.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fx.resolver.callCount() != 1 || len(fx.adjuster.all()) != 1 {
		t.Errorf("resolução legítima = %d/%d, want 1/1 (slot livre)", fx.resolver.callCount(), len(fx.adjuster.all()))
	}
}
