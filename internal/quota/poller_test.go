package quota

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/store"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Testes do poller (RF-17) com um serviço REAL — fontes, descriptografador e
// leitor falsos, view em memória real —, dependências de estado falsas, LRU e
// auditor falsos e relógio injetado.
// =============================================================================

const (
	pollHostSupported   = "api.zai.test"
	pollHostUnsupported = "api.other.test"
	pollBaseSupported   = "https://" + pollHostSupported + "/v4"
	pollBaseUnsupported = "https://" + pollHostUnsupported + "/v1"
	pollProvZai         = domain.ID(3)
	pollProvOther       = domain.ID(4)
	// pollProvInactive tem leitor no host — só o IsActive=false o diferencia.
	pollProvInactive = domain.ID(5)
)

var pollNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// Compile-time: os falsos satisfazem as portas.
var (
	_ KeySource                    = (*pollKeySource)(nil)
	_ ProviderSource               = (*pollProviderSource)(nil)
	_ domain.KeyDecryptor          = (*pollDecryptor)(nil)
	_ domain.QuotaReader           = (*pollReader)(nil)
	_ PollerDeps                   = (*fakePollerDeps)(nil)
	_ domain.LRUStore              = (*fakeLRU)(nil)
	_ routing.KeyTransitionAuditor = (*fakeAuditor)(nil)
)

// pollKeySource lista chaves na ordem dada e pode falhar na listagem. getErr
// e getStatus simulam, no GetByID, um banco que mudou depois da listagem
// (disable manual durante a rodada) ou que falhou na recarga — definidos
// antes da rodada, sem escrita concorrente.
type pollKeySource struct {
	keys      []domain.ProviderKey
	listErr   error
	mu        sync.Mutex
	lists     int
	getErr    error
	getStatus map[domain.ID]domain.KeyStatus
	getReason map[domain.ID]domain.KeyDisabledReason
}

func (s *pollKeySource) GetByID(_ context.Context, _ domain.OrganizationID, id domain.ID) (*domain.ProviderKey, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	for i := range s.keys {
		if s.keys[i].ID == id {
			k := s.keys[i]
			if st, ok := s.getStatus[id]; ok {
				k.Status = st
			}
			if reason, ok := s.getReason[id]; ok {
				k.DisabledReason = &reason
			}
			return &k, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *pollKeySource) ListAll(ctx context.Context, _ domain.OrganizationID) ([]domain.ProviderKey, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]domain.ProviderKey, len(s.keys))
	copy(out, s.keys)
	return out, nil
}

// pollProviderSource resolve provedores por ID e pode falhar.
type pollProviderSource struct {
	byID  map[domain.ID]domain.Provider
	mu    sync.Mutex
	calls int
	err   error
}

func (s *pollProviderSource) GetByID(ctx context.Context, _ domain.OrganizationID, id domain.ID) (*domain.Provider, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	p, ok := s.byID[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return &p, nil
}

func (s *pollProviderSource) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// pollDecryptor devolve, como plaintext, um identificador da chave ("key-<id>"):
// o leitor falso assim sabe qual chave está sendo lida — sem segredo real.
type pollDecryptor struct {
	mu    sync.Mutex
	calls int
	err   error
}

func plaintextOf(id domain.ID) string { return "key-" + strconv.FormatInt(int64(id), 10) }

func idOfPlaintext(s string) domain.ID {
	n, _ := strconv.Atoi(strings.TrimPrefix(s, "key-"))
	return domain.ID(n)
}

func (d *pollDecryptor) Decrypt(_ context.Context, k domain.ProviderKey) ([]byte, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	return []byte(plaintextOf(k.ID)), nil
}

func (d *pollDecryptor) Calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// pollReader responde por chave (identificada pelo plaintext), decide o
// suporte por host e mede a concorrência das leituras.
type pollReader struct {
	mu          sync.Mutex
	hosts       map[string]bool // host → suportado
	snaps       map[domain.ID]*domain.QuotaSnapshot
	errs        map[domain.ID]error
	calls       int
	inFlight    int
	maxInFlight int
	deadline    time.Time
	hasDeadline bool
	gate        chan struct{} // se não-nil, cada leitura espera o fecho
	arrived     chan struct{} // se não-nil, sinaliza o início de cada leitura
}

func (r *pollReader) Supports(baseURL string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosts[hostOf(baseURL)]
}

func (r *pollReader) ReadQuota(ctx context.Context, _, apiKey string) (*domain.QuotaSnapshot, error) {
	r.mu.Lock()
	r.calls++
	r.inFlight++
	if r.inFlight > r.maxInFlight {
		r.maxInFlight = r.inFlight
	}
	r.deadline, r.hasDeadline = ctx.Deadline()
	gate, arrived := r.gate, r.arrived
	r.mu.Unlock()

	if arrived != nil {
		arrived <- struct{}{}
	}
	if gate != nil {
		<-gate
	}

	r.mu.Lock()
	r.inFlight--
	r.mu.Unlock()

	id := idOfPlaintext(apiKey)
	if err, ok := r.errs[id]; ok {
		return nil, err
	}
	if s, ok := r.snaps[id]; ok {
		c := *s
		return &c, nil
	}
	// Sem fotografia cadastrada: plano folgado, nada a fazer.
	return pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour))), nil
}

func (r *pollReader) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *pollReader) MaxInFlight() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxInFlight
}

func (r *pollReader) Deadline() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadline, r.hasDeadline
}

type disableCall struct {
	keyID                   domain.ID
	reason                  domain.KeyDisabledReason
	until                   time.Time
	errorCount, consecutive int
	hint                    *string
}

type adjustCall struct {
	keyID  domain.ID
	reason domain.KeyDisabledReason
	until  time.Time
	hint   *string
}

// applyCall é uma ApplyTestStatus pedida ao repositório (desativação sem
// retorno agendado do #60): until nil = disabled_until NULL.
type applyCall struct {
	keyID  domain.ID
	ok     bool
	reason domain.KeyDisabledReason
	until  *time.Time
	hint   *string
}

// fakePollerDeps registra as transições pedidas ao repositório.
type fakePollerDeps struct {
	mu        sync.Mutex
	disables  []disableCall
	adjusts   []adjustCall
	applies   []applyCall
	transErr  error
	adjustErr error
	applyErr  error
}

func (d *fakePollerDeps) TransitionToAutoDisabled(_ context.Context, _ domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, until time.Time, errorCount, consecutive int, hint *string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.transErr != nil {
		return d.transErr
	}
	d.disables = append(d.disables, disableCall{keyID, reason, until, errorCount, consecutive, hint})
	return nil
}

func (d *fakePollerDeps) AdjustAutoDisabled(_ context.Context, _ domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, until time.Time, hint *string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adjustErr != nil {
		return d.adjustErr
	}
	d.adjusts = append(d.adjusts, adjustCall{keyID, reason, until, hint})
	return nil
}

func (d *fakePollerDeps) ApplyTestStatus(_ context.Context, _ domain.OrganizationID, keyID domain.ID, ok bool, reason domain.KeyDisabledReason, until *time.Time, hint *string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.applyErr != nil {
		return d.applyErr
	}
	d.applies = append(d.applies, applyCall{keyID, ok, reason, until, hint})
	return nil
}

func (d *fakePollerDeps) snapshot() ([]disableCall, []adjustCall) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]disableCall(nil), d.disables...), append([]adjustCall(nil), d.adjusts...)
}

func (d *fakePollerDeps) appliesSnapshot() []applyCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]applyCall(nil), d.applies...)
}

// fakeLRU registra as notificações de saída do pool.
type fakeLRU struct {
	mu       sync.Mutex
	disabled []domain.ID
	err      error
}

func (f *fakeLRU) PickLeastUsed(context.Context, domain.ID, []domain.ID) (*domain.KeyCandidate, error) {
	return nil, domain.ErrNoKeysAvailable
}

func (f *fakeLRU) MarkUsed(context.Context, domain.ID) error { return nil }

func (f *fakeLRU) OnKeyDisabled(_ context.Context, keyID domain.ID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disabled = append(f.disabled, keyID)
	return f.err
}

func (f *fakeLRU) OnKeyReenabled(context.Context, domain.ID, domain.ID) error { return nil }

func (f *fakeLRU) EnsureCandidate(context.Context, domain.ID, domain.ID) error { return nil }

func (f *fakeLRU) Disabled() []domain.ID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ID(nil), f.disabled...)
}

// fakeAuditor registra os eventos de transição.
type auditEvent struct {
	orgID  domain.OrganizationID
	keyID  domain.ID
	action string
	meta   map[string]any
}

type fakeAuditor struct {
	mu     sync.Mutex
	events []auditEvent
	err    error
}

func (f *fakeAuditor) AppendKeyTransition(_ context.Context, orgID domain.OrganizationID, keyID domain.ID, action string, metadata any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	meta, _ := metadata.(map[string]any)
	f.events = append(f.events, auditEvent{orgID, keyID, action, meta})
	return f.err
}

func (f *fakeAuditor) Events() []auditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]auditEvent(nil), f.events...)
}

// fakePollCounters registra as chamadas de métrica do poller.
type fakePollCounters struct {
	mu       sync.Mutex
	disabled []string
	poll     int
}

func (c *fakePollCounters) keyDisabled(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disabled = append(c.disabled, reason)
}

func (c *fakePollCounters) quotaPollDisable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.poll++
}

func (c *fakePollCounters) counts() ([]string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.disabled...), c.poll
}

// pollEnv reúne as dependências de um teste do poller.
type pollEnv struct {
	t       *testing.T
	now     time.Time
	keys    *pollKeySource
	provs   *pollProviderSource
	dec     *pollDecryptor
	reader  *pollReader
	view    *store.MemoryQuotaView
	deps    *fakePollerDeps
	lru     *fakeLRU
	auditor *fakeAuditor
	count   *fakePollCounters
	logs    *bytes.Buffer
	logger  *slog.Logger
	svc     *Service
	poller  *Poller
}

// newPollEnv monta o serviço real (leitor suportado para pollProvZai) e o
// poller com LRU e auditor falsos.
func newPollEnv(t *testing.T, keys []domain.ProviderKey) *pollEnv {
	t.Helper()
	e := &pollEnv{
		t:    t,
		now:  pollNow,
		keys: &pollKeySource{keys: keys},
		provs: &pollProviderSource{byID: map[domain.ID]domain.Provider{
			pollProvZai:      {ID: pollProvZai, OrgID: testOrg, Slug: "zai", BaseURL: pollBaseSupported, IsActive: true},
			pollProvOther:    {ID: pollProvOther, OrgID: testOrg, Slug: "other", BaseURL: pollBaseUnsupported, IsActive: true},
			pollProvInactive: {ID: pollProvInactive, OrgID: testOrg, Slug: "off", BaseURL: pollBaseSupported, IsActive: false},
		}},
		dec: &pollDecryptor{},
		reader: &pollReader{
			hosts: map[string]bool{pollHostSupported: true},
			snaps: map[domain.ID]*domain.QuotaSnapshot{},
			errs:  map[domain.ID]error{},
		},
		view:    store.NewMemoryQuotaView(),
		deps:    &fakePollerDeps{},
		lru:     &fakeLRU{},
		auditor: &fakeAuditor{},
		count:   &fakePollCounters{},
		logs:    &bytes.Buffer{},
	}
	// Logger cru de teste: prova que o próprio poller não emite o segredo.
	e.logger = slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.svc = NewService(e.keys, e.provs, e.dec, e.reader, e.view,
		Config{ReadTimeout: cfgDefaultTout, SnapshotTTL: cfgDefaultTTL}, e.logger,
		WithClock(func() time.Time { return e.now }))
	e.svc.count = func(string, string) {} // não toca o registro Prometheus global
	e.poller = e.newPoller(PollerConfig{}, e.lru, e.auditor)
	return e
}

// newPoller monta um poller sobre o ambiente — permite variar config, LRU,
// auditor e opções.
func (e *pollEnv) newPoller(cfg PollerConfig, lru domain.LRUStore, auditor routing.KeyTransitionAuditor, opts ...PollerOption) *Poller {
	p := NewPoller(e.svc, e.keys, e.provs, e.deps, lru, auditor, testOrg, cfg, e.logger,
		append([]PollerOption{WithPollerClock(func() time.Time { return e.now })}, opts...)...)
	p.count = pollCounters{keyDisabled: e.count.keyDisabled, quotaPollDisable: e.count.quotaPollDisable}
	return p
}

func pollKey(id, provID domain.ID, status domain.KeyStatus, reason domain.KeyDisabledReason, until *time.Time, errCount, consecutive int) domain.ProviderKey {
	k := domain.ProviderKey{
		ID: id, ProviderID: provID, OrgID: testOrg, Status: status,
		Label:          "chave " + strconv.FormatInt(int64(id), 10),
		EncryptedValue: []byte("cifrado"),
		// A desativação antecipada não pode depender de erro prévio — mas os
		// contadores que existirem têm de ser repassados como estão.
		ErrorCount: errCount, ConsecutiveErrors: consecutive,
	}
	if reason != "" {
		k.DisabledReason = &reason
	}
	if status != domain.KeyStatusEnabled {
		k.DisabledUntil = until
	}
	return k
}

func pollWindow(kind domain.QuotaWindowKind, used float64, reset time.Time) domain.QuotaWindow {
	return domain.QuotaWindow{Kind: kind, Label: string(kind), UsedPct: fp(used), ResetAt: &reset}
}

func pollSnap(windows ...domain.QuotaWindow) *domain.QuotaSnapshot {
	return &domain.QuotaSnapshot{Source: "zai", PlanLabel: "GLM Coding Lite", Windows: windows}
}

func timePtr(t time.Time) *time.Time { return &t }

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (e *pollEnv) run() PollReport {
	e.t.Helper()
	rep, err := e.poller.RunOnce(context.Background())
	if err != nil {
		e.t.Fatalf("RunOnce: %v", err)
	}
	return rep
}

// requireNoStateChange afirma que nada além da leitura aconteceu: nenhuma
// transição pedida, nenhum evento de auditoria, nenhuma notificação do LRU e
// nenhuma métrica de desativação.
func (e *pollEnv) requireNoStateChange() {
	e.t.Helper()
	if d, a := e.deps.snapshot(); len(d) != 0 || len(a) != 0 || len(e.deps.appliesSnapshot()) != 0 {
		e.t.Errorf("estado mudou: disables=%+v adjusts=%+v applies=%+v", d, a, e.deps.appliesSnapshot())
	}
	if ev := e.auditor.Events(); len(ev) != 0 {
		e.t.Errorf("auditoria emitida sem mudança de estado: %+v", ev)
	}
	if lru := e.lru.Disabled(); len(lru) != 0 {
		e.t.Errorf("LRU notificado sem mudança de estado: %v", lru)
	}
	if disabled, poll := e.count.counts(); poll != 0 || len(disabled) != 0 {
		e.t.Errorf("métricas de desativação emitidas: keyDisabled=%v quotaPollDisable=%d", disabled, poll)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout esperando: %s", what)
}

// -----------------------------------------------------------------------------
// Desativação de chave ativa
// -----------------------------------------------------------------------------

// TestPoller_AtivaJanelaEsgotada_DesativaComARenovacaoReal: chave ativa com
// janela em 100% e renovação futura sai do pool com exatamente essa data; os
// contadores atuais são repassados (não zerados); a auditoria leva
// trigger=quota_poll; as métricas contam; o LRU é notificado; a view recebeu
// a leitura.
func TestPoller_AtivaJanelaEsgotada_DesativaComARenovacaoReal(t *testing.T) {
	reset := pollNow.Add(90 * time.Minute)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(11, pollProvZai, domain.KeyStatusEnabled, "", nil, 3, 2)})
	e.reader.snaps[11] = pollSnap(
		pollWindow(domain.QuotaWindow5h, 100, reset),
		pollWindow(domain.QuotaWindowWeekly, 40, pollNow.Add(2*time.Hour)),
	)

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Disabled:1}", rep)
	}

	d, a := e.deps.snapshot()
	if len(a) != 0 || len(d) != 1 {
		t.Fatalf("deps: disables=%+v adjusts=%+v, want 1/0", d, a)
	}
	got := d[0]
	if got.keyID != 11 || got.reason != domain.ReasonQuotaExceeded || !got.until.Equal(reset) {
		t.Errorf("desativação = %+v, want chave 11 quota_exceeded até %v", got, reset)
	}
	if got.errorCount != 3 || got.consecutive != 2 {
		t.Errorf("contadores repassados = %d/%d, want 3/2 (nunca zerados)", got.errorCount, got.consecutive)
	}
	if got.hint == nil || *got.hint != reset.Format(time.RFC3339) {
		t.Errorf("hint = %v, want %s", got.hint, reset.Format(time.RFC3339))
	}

	// Métricas: uma desativação "auto" (como o fluxo síncrono) e uma pelo poller.
	disabled, poll := e.count.counts()
	if poll != 1 || len(disabled) != 1 || disabled[0] != "auto" {
		t.Errorf("métricas: keyDisabled=%v quotaPollDisable=%d, want [auto] 1", disabled, poll)
	}

	// Auditoria: a mesma ação do fluxo síncrono, com o gatilho da leitura e a
	// camada no vocabulário de ClassifyLimitLayer.
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionAutoDisable || ev[0].keyID != 11 || ev[0].orgID != testOrg {
		t.Fatalf("auditoria = %+v, want 1 evento %s da chave 11", ev, routing.AuditActionAutoDisable)
	}
	for k, want := range map[string]any{
		"trigger":        "quota_poll",
		"reason":         "quota_exceeded",
		"disabled_until": reset.Format(time.RFC3339),
		"limit_layer":    routing.LimitLayerWindow5h,
		"window_kind":    "5h",
		"source":         "zai",
		"read_at":        pollNow.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}

	// LRU notificado; view alimentada com a leitura.
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 11 {
		t.Errorf("LRU disabled = %v, want [11]", lru)
	}
	if snap, ok := e.view.Get(11); !ok || snap.KeyID != 11 || !snap.ReadAt.Equal(pollNow) {
		t.Errorf("view não recebeu a leitura: ok=%v snap=%+v", ok, snap)
	}
}

// TestPoller_VariasJanelasEsgotadas_RenovacaoMaisTardia: com duas janelas em
// 100%, vale a renovação mais tardia e a camada auditada é a dessa janela.
func TestPoller_VariasJanelasEsgotadas_RenovacaoMaisTardia(t *testing.T) {
	r1, r2 := pollNow.Add(time.Hour), pollNow.Add(3*time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(1, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.snaps[1] = pollSnap(
		pollWindow(domain.QuotaWindow5h, 100, r1),
		pollWindow(domain.QuotaWindowMonthly, 100, r2),
	)
	e.run()

	d, _ := e.deps.snapshot()
	if len(d) != 1 || !d[0].until.Equal(r2) {
		t.Fatalf("desativação = %+v, want até %v (renovação mais tardia)", d, r2)
	}
	if ev := e.auditor.Events(); len(ev) != 1 || ev[0].meta["limit_layer"] != routing.LimitLayerMonthly || ev[0].meta["window_kind"] != "monthly" {
		t.Errorf("camada auditada = %v, want %s (monthly)", ev, routing.LimitLayerMonthly)
	}
}

// TestPoller_LimitLayerVocabulario: o limit_layer auditado usa o vocabulário
// de ClassifyLimitLayer (window_5h/weekly/monthly/other) — o mesmo dos eventos
// do fluxo síncrono — e nunca o Kind cru; o Kind cru vai em window_kind.
func TestPoller_LimitLayerVocabulario(t *testing.T) {
	for _, tc := range []struct {
		kind     domain.QuotaWindowKind
		wantHint string
		want     string
	}{
		{domain.QuotaWindow5h, "5h", routing.LimitLayerWindow5h},
		{domain.QuotaWindowWeekly, "weekly", routing.LimitLayerWeekly},
		{domain.QuotaWindowMonthly, "monthly", routing.LimitLayerMonthly},
		{domain.QuotaWindowOther, "other", routing.LimitLayerOther},
		{"", "", routing.LimitLayerOther}, // janela sem Kind (leitor antigo)
	} {
		t.Run("kind="+string(tc.kind), func(t *testing.T) {
			e := newPollEnv(t, []domain.ProviderKey{pollKey(1, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
			e.reader.snaps[1] = pollSnap(pollWindow(tc.kind, 100, pollNow.Add(time.Hour)))
			e.run()

			ev := e.auditor.Events()
			if len(ev) != 1 {
				t.Fatalf("auditoria = %+v, want 1 evento", ev)
			}
			if got := ev[0].meta["limit_layer"]; got != tc.want {
				t.Errorf("limit_layer = %v, want %q (vocabulário de ClassifyLimitLayer)", got, tc.want)
			}
			if got := ev[0].meta["window_kind"]; got != tc.wantHint {
				t.Errorf("window_kind = %v, want %q (Kind cru)", got, tc.wantHint)
			}
		})
	}

	// Travamento explícito do dialeto: a camada lida pela API para a janela de
	// 5h é a MESMA que o fluxo síncrono classifica no erro 1316 do Z.ai.
	layer, _ := routing.ClassifyLimitLayer("zai", 429, `{"code":"1316","msg":"usage limit for this period"}`)
	if layer != limitLayerOf(domain.QuotaWindow5h) {
		t.Errorf("ClassifyLimitLayer(1316) = %q, diverge de limitLayerOf(5h) = %q", layer, limitLayerOf(domain.QuotaWindow5h))
	}
}

// TestPoller_AtivaSemJanelaEsgotada_NaoDesativa: a desativação exige janela em
// 100% E renovação futura — 99,9%, leitura velha (renovação no passado), plano
// sem janelas ou sem percentual deixam a chave no pool.
func TestPoller_AtivaSemJanelaEsgotada_NaoDesativa(t *testing.T) {
	future := pollNow.Add(time.Hour)
	cases := map[string]*domain.QuotaSnapshot{
		"quase cheia":     pollSnap(pollWindow(domain.QuotaWindow5h, 99.9, future)),
		"renovação velha": pollSnap(pollWindow(domain.QuotaWindow5h, 100, pollNow.Add(-time.Minute))),
		"sem janelas":     pollSnap(),
		"sem percentual":  {Source: "zai", Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindow5h, ResetAt: &future}}},
	}
	for name, snap := range cases {
		t.Run(name, func(t *testing.T) {
			e := newPollEnv(t, []domain.ProviderKey{pollKey(1, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
			e.reader.snaps[1] = snap
			if rep := e.run(); rep != (PollReport{Read: 1}) {
				t.Errorf("relatório = %+v, want {Read:1}", rep)
			}
			e.requireNoStateChange()
		})
	}
}

// -----------------------------------------------------------------------------
// Ajuste de chave auto-desativada
// -----------------------------------------------------------------------------

// TestPoller_AutoDesativadaPorQuota_JanelaRenovada_VoltaAgora: chave
// desativada por cota cuja leitura já não mostra janela esgotada tem a data
// de desbloqueio corrigida para agora — o agendador existente devolve a chave
// no próximo tick. Ajuste não é desativação: nenhuma métrica nem LRU.
func TestPoller_AutoDesativadaPorQuota_JanelaRenovada_VoltaAgora(t *testing.T) {
	until := pollNow.Add(time.Hour)
	reason := domain.ReasonQuotaExceeded
	e := newPollEnv(t, []domain.ProviderKey{pollKey(12, pollProvZai, domain.KeyStatusAutoDisabled, reason, &until, 5, 5)})
	e.reader.snaps[12] = pollSnap(
		pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)),
		pollWindow(domain.QuotaWindowWeekly, 55, pollNow.Add(48*time.Hour)),
	)

	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 1 {
		t.Fatalf("deps: disables=%+v adjusts=%+v, want 0/1", d, a)
	}
	got := a[0]
	if got.keyID != 12 || got.reason != domain.ReasonQuotaExceeded || !got.until.Equal(pollNow) {
		t.Errorf("ajuste = %+v, want chave 12 quota_exceeded até %v (agora)", got, pollNow)
	}
	if got.hint == nil || *got.hint != pollNow.Format(time.RFC3339) {
		t.Errorf("hint = %v, want %s", got.hint, pollNow.Format(time.RFC3339))
	}
	if disabled, poll := e.count.counts(); poll != 0 || len(disabled) != 0 {
		t.Errorf("ajuste não deveria contar como desativação: keyDisabled=%v quotaPollDisable=%d", disabled, poll)
	}
	if lru := e.lru.Disabled(); len(lru) != 0 {
		t.Errorf("ajuste não deveria tocar o LRU: %v", lru)
	}

	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionQuotaAdjust || ev[0].keyID != 12 {
		t.Fatalf("auditoria = %+v, want 1 evento %s da chave 12", ev, routing.AuditActionQuotaAdjust)
	}
	for k, want := range map[string]any{
		"trigger":                 "quota_poll",
		"reason":                  "quota_exceeded",
		"renewed":                 true,
		"disabled_until":          pollNow.Format(time.RFC3339),
		"previous_reason":         "quota_exceeded",
		"previous_disabled_until": until.Format(time.RFC3339),
		"source":                  "zai",
		"read_at":                 pollNow.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}
}

// TestPoller_AutoDesativadaPorQuota_AindaEsgotada_DataRefinada: a data
// provisória (texto do erro ou espera) vira a renovação real informada.
func TestPoller_AutoDesativadaPorQuota_AindaEsgotada_DataRefinada(t *testing.T) {
	provisional := pollNow.Add(30 * time.Minute)
	real := pollNow.Add(5 * time.Hour)
	reason := domain.ReasonQuotaExceeded
	e := newPollEnv(t, []domain.ProviderKey{pollKey(13, pollProvZai, domain.KeyStatusAutoDisabled, reason, &provisional, 5, 5)})
	e.reader.snaps[13] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, real))

	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	_, a := e.deps.snapshot()
	if len(a) != 1 || a[0].reason != domain.ReasonQuotaExceeded || !a[0].until.Equal(real) {
		t.Fatalf("ajuste = %+v, want quota_exceeded até %v", a, real)
	}
	if ev := e.auditor.Events(); len(ev) != 1 || ev[0].meta["renewed"] != false {
		t.Errorf("auditoria = %+v, want renewed=false", ev)
	}
}

// TestPoller_AjusteIdempotente_DuasRodadas: com a janela ainda esgotada e a
// data armazenada já igual à renovação real, a rodada seguinte não reescreve
// nem reaudita — só uma leitura. Reproduz o defeito do ambiente real: quatro
// chaves reajustadas e quatro eventos de auditoria por rodada, para sempre.
func TestPoller_AjusteIdempotente_DuasRodadas(t *testing.T) {
	reset := pollNow.Add(3 * time.Hour)
	provisional := pollNow.Add(30 * time.Minute)
	key := pollKey(18, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &provisional, 5, 5)
	e := newPollEnv(t, []domain.ProviderKey{key})
	e.reader.snaps[18] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, reset))

	// Rodada 1: a data provisória vira a renovação real.
	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	if _, a := e.deps.snapshot(); len(a) != 1 || !a[0].until.Equal(reset) {
		t.Fatalf("rodada 1: ajustes = %+v, want 1 até %v", a, reset)
	}
	if ev := e.auditor.Events(); len(ev) != 1 {
		t.Fatalf("rodada 1: auditoria = %+v, want 1 evento", ev)
	}

	// O que o banco devolve na rodada seguinte: motivo e data já corrigidos
	// (o poller relê as chaves via ListAll a cada rodada).
	reason := domain.ReasonQuotaExceeded
	e.keys.keys[0].DisabledReason = &reason
	e.keys.keys[0].DisabledUntil = timePtr(reset)

	// Rodada 2: mesma janela esgotada, mesma renovação — nada a fazer.
	if rep := e.run(); rep != (PollReport{Read: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1} (Adjusted == 0)", rep)
	}
	if _, a := e.deps.snapshot(); len(a) != 1 {
		t.Errorf("ajustes acumulados = %d, want exatamente 1", len(a))
	}
	if ev := e.auditor.Events(); len(ev) != 1 {
		t.Errorf("eventos de auditoria acumulados = %d, want exatamente 1", len(ev))
	}
	// A decisão de não ajustar deixa no máximo um rastro de depuração.
	traces := 0
	for _, line := range strings.Split(e.logs.String(), "\n") {
		if strings.Contains(line, "nothing to adjust") {
			traces++
			if !strings.Contains(line, `"level":"DEBUG"`) {
				t.Errorf("rastro da decisão deveria ser Debug; linha: %s", line)
			}
		}
	}
	if traces != 1 {
		t.Errorf("linhas de depuração 'nothing to adjust' = %d, want 1 (só a rodada 2)", traces)
	}
}

// TestPoller_AjusteIdempotente_JaNaRenovacaoReal: a forma exata vista no
// ambiente real — chave já com motivo e data corretos — não gera nenhuma
// gravação nem evento em rodada alguma.
func TestPoller_AjusteIdempotente_JaNaRenovacaoReal(t *testing.T) {
	reset := pollNow.Add(3 * time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(19, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, timePtr(reset), 5, 5)})
	e.reader.snaps[19] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, reset))

	for round := 1; round <= 2; round++ {
		if rep := e.run(); rep != (PollReport{Read: 1}) {
			t.Errorf("rodada %d: relatório = %+v, want {Read:1}", round, rep)
		}
	}
	e.requireNoStateChange()
}

// TestPoller_AjusteTolerancia: a data armazenada só conta como "já é a
// renovação real" dentro de um segundo de diferença; além disso o ajuste
// acontece e leva a renovação lida.
func TestPoller_AjusteTolerancia(t *testing.T) {
	reset := pollNow.Add(3 * time.Hour)
	cases := []struct {
		name   string
		diff   time.Duration
		adjust bool
	}{
		{"igual", 0, false},
		{"meio segundo antes", -500 * time.Millisecond, false},
		{"um segundo depois (limite)", time.Second, false},
		{"um segundo e um milissegundo depois", time.Second + time.Millisecond, true},
		{"dois segundos antes", -2 * time.Second, true},
		{"dois segundos depois", 2 * time.Second, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			until := reset.Add(tc.diff)
			e := newPollEnv(t, []domain.ProviderKey{pollKey(20, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 5, 5)})
			e.reader.snaps[20] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, reset))

			want := PollReport{Read: 1}
			if tc.adjust {
				want.Adjusted = 1
			}
			if rep := e.run(); rep != want {
				t.Errorf("relatório = %+v, want %+v", rep, want)
			}
			_, a := e.deps.snapshot()
			if len(a) != boolToInt(tc.adjust) {
				t.Fatalf("ajustes = %+v, want %d", a, boolToInt(tc.adjust))
			}
			if tc.adjust && !a[0].until.Equal(reset) {
				t.Errorf("ajuste até %v, want a renovação lida %v", a[0].until, reset)
			}
			if ev := e.auditor.Events(); len(ev) != boolToInt(tc.adjust) {
				t.Errorf("eventos de auditoria = %d, want %d", len(ev), boolToInt(tc.adjust))
			}
		})
	}

	// Sem data armazenada não há com o que comparar: ajusta.
	t.Run("sem data (nil)", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{pollKey(20, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, nil, 5, 5)})
		e.reader.snaps[20] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, reset))
		if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
		}
	})
}

// TestPoller_AjusteParseFailedRetryInstanteIgual: motivo parse_failed_retry
// nunca é no-op — vira quota_exceeded mesmo com a data já igual à renovação.
func TestPoller_AjusteParseFailedRetryInstanteIgual(t *testing.T) {
	reset := pollNow.Add(3 * time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(21, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonParseFailedRetry, timePtr(reset), 0, 0)})
	e.reader.snaps[21] = pollSnap(pollWindow(domain.QuotaWindowWeekly, 100, reset))

	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	if _, a := e.deps.snapshot(); len(a) != 1 || a[0].reason != domain.ReasonQuotaExceeded || !a[0].until.Equal(reset) {
		t.Fatalf("ajustes = %+v, want 1 para quota_exceeded até %v", a, reset)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionQuotaAdjust || ev[0].meta["previous_reason"] != string(domain.ReasonParseFailedRetry) {
		t.Errorf("auditoria = %+v, want 1 quota_adjust vindo de parse_failed_retry", ev)
	}
}

// TestPoller_AjusteParaAgora_RespeitaGuardaDataVencida: com a janela renovada,
// a data vira "agora" só enquanto a chave ainda está bloqueada (disabled_until
// nil ou futuro); com a data já vencida (ou exatamente agora) nada é escrito
// nem auditado — o agendador de reativação devolve a chave em ≤ 30 s.
func TestPoller_AjusteParaAgora_RespeitaGuardaDataVencida(t *testing.T) {
	renewed := pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))
	reason := domain.ReasonQuotaExceeded

	cases := []struct {
		name   string
		until  *time.Time
		adjust bool
	}{
		{"ainda bloqueada (futura)", timePtr(pollNow.Add(time.Minute)), true},
		{"sem data (nil)", nil, true},
		{"data no passado", timePtr(pollNow.Add(-time.Second)), false},
		{"data exatamente agora", timePtr(pollNow), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPollEnv(t, []domain.ProviderKey{pollKey(15, pollProvZai, domain.KeyStatusAutoDisabled, reason, tc.until, 5, 5)})
			e.reader.snaps[15] = renewed

			want := PollReport{Read: 1}
			if tc.adjust {
				want.Adjusted = 1
			}
			if rep := e.run(); rep != want {
				t.Errorf("relatório = %+v, want %+v", rep, want)
			}
			d, a := e.deps.snapshot()
			if len(d) != 0 || len(a) != boolToInt(tc.adjust) {
				t.Errorf("deps: disables=%+v adjusts=%+v, want 0/%d", d, a, boolToInt(tc.adjust))
			}
			if ev := e.auditor.Events(); len(ev) != boolToInt(tc.adjust) {
				t.Errorf("auditoria = %+v, want %d evento(s)", ev, boolToInt(tc.adjust))
			}
		})
	}

	// A guarda vale só para o caminho "renovada → agora": com a janela ainda
	// esgotada, a data é corrigida para a renovação real mesmo que a atual
	// já tenha vencido.
	t.Run("ainda esgotada com data vencida é corrigida", func(t *testing.T) {
		past, real := pollNow.Add(-time.Hour), pollNow.Add(3*time.Hour)
		e := newPollEnv(t, []domain.ProviderKey{pollKey(16, pollProvZai, domain.KeyStatusAutoDisabled, reason, &past, 5, 5)})
		e.reader.snaps[16] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, real))
		if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
		}
		if _, a := e.deps.snapshot(); len(a) != 1 || !a[0].until.Equal(real) {
			t.Fatalf("ajuste = %+v, want até %v (renovação real)", a, real)
		}
	})

	// parse_failed_retry com janela renovada continua sem ajuste (a espera
	// progressiva segue valendo) — a guarda não muda essa regra.
	t.Run("parse_failed_retry renovada continua sem ajuste", func(t *testing.T) {
		future := pollNow.Add(time.Minute)
		e := newPollEnv(t, []domain.ProviderKey{pollKey(17, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonParseFailedRetry, &future, 0, 0)})
		e.reader.snaps[17] = renewed
		if rep := e.run(); rep != (PollReport{Read: 1}) {
			t.Errorf("relatório = %+v, want {Read:1}", rep)
		}
		e.requireNoStateChange()
	})
}

// TestPoller_AutoDesativadaParseFailedRetry: a espera progressiva após falha
// de parse vira cota esgotada quando a leitura mostra a janela em 100% (com a
// renovação real); sem janela esgotada, a espera segue valendo — nada muda.
func TestPoller_AutoDesativadaParseFailedRetry(t *testing.T) {
	until := pollNow.Add(15 * time.Minute)
	reason := domain.ReasonParseFailedRetry
	key := pollKey(14, pollProvZai, domain.KeyStatusAutoDisabled, reason, &until, 0, 0)
	reset := pollNow.Add(2 * time.Hour)

	t.Run("janela esgotada vira quota_exceeded", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{key})
		e.reader.snaps[14] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
		if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Adjusted:1}", rep)
		}
		_, a := e.deps.snapshot()
		if len(a) != 1 || a[0].reason != domain.ReasonQuotaExceeded || !a[0].until.Equal(reset) {
			t.Fatalf("ajuste = %+v, want quota_exceeded até %v", a, reset)
		}
		ev := e.auditor.Events()
		if len(ev) != 1 || ev[0].meta["previous_reason"] != string(domain.ReasonParseFailedRetry) || ev[0].meta["renewed"] != false {
			t.Errorf("auditoria = %+v, want previous_reason=parse_failed_retry renewed=false", ev)
		}
	})

	t.Run("sem janela esgotada nada muda", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{key})
		e.reader.snaps[14] = pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))
		if rep := e.run(); rep != (PollReport{Read: 1}) {
			t.Errorf("relatório = %+v, want {Read:1}", rep)
		}
		e.requireNoStateChange()
	})
}

// -----------------------------------------------------------------------------
// O que nunca muda estado
// -----------------------------------------------------------------------------

// TestPoller_ErroDeLeitura_NaoMudaEstado: toda classe de erro — inclusive
// auth_failed, que no Kimi não impede a chave de conversar — deixa a chave
// como está, tanto ativa quanto auto-desativada por cota (que NÃO é antecipada
// para "agora" por falta de leitura). Só a métrica (já contada pelo serviço) e
// o log com key_id, host e kind — nunca o segredo.
func TestPoller_ErroDeLeitura_NaoMudaEstado(t *testing.T) {
	until := pollNow.Add(time.Hour)
	kinds := []domain.QuotaErrorKind{domain.QuotaErrAuthFailed, domain.QuotaErrProvider, domain.QuotaErrMalformed, domain.QuotaErrNetwork}
	for _, kind := range kinds {
		for _, status := range []domain.KeyStatus{domain.KeyStatusEnabled, domain.KeyStatusAutoDisabled} {
			t.Run(string(kind)+"/"+string(status), func(t *testing.T) {
				key := pollKey(21, pollProvZai, status, domain.ReasonQuotaExceeded, &until, 1, 1)
				e := newPollEnv(t, []domain.ProviderKey{key})
				e.reader.errs[21] = &domain.QuotaError{Kind: kind, Source: "kimi", Status: 401, Msg: "Bearer " + fakeSecret}

				if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
					t.Errorf("relatório = %+v, want {Read:1 Failed:1}", rep)
				}
				e.requireNoStateChange()

				logs := e.logs.String()
				if strings.Contains(logs, fakeSecret) {
					t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", logs)
				}
				for _, want := range []string{`"key_id":21`, `"host":"` + pollHostSupported + `"`, `"kind":"` + string(kind) + `"`} {
					if !strings.Contains(logs, want) {
						t.Errorf("log deveria conter %s; logs:\n%s", want, logs)
					}
				}
			})
		}
	}

	t.Run("erro local/decrypt", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{pollKey(21, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
		e.dec.err = errors.New("kek antiga")
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Failed:1}", rep)
		}
		if e.reader.Calls() != 0 {
			t.Errorf("sem decifragem não há rede; read calls = %d", e.reader.Calls())
		}
		e.requireNoStateChange()
		if !strings.Contains(e.logs.String(), `"kind":"local"`) {
			t.Errorf("esperava kind=local no log; logs:\n%s", e.logs.String())
		}
	})
}

// TestPoller_ProvedorSemLeitor_ZeroLeituras: host sem leitor não decifra e não
// chama rede; a chave conta como pulada. O provedor é consultado uma única vez
// na rodada (cache) — o serviço não chega a procurá-lo.
func TestPoller_ProvedorSemLeitor_ZeroLeituras(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{
		pollKey(31, pollProvOther, domain.KeyStatusEnabled, "", nil, 0, 0),
		pollKey(32, pollProvOther, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, nil, 0, 0),
	})
	if rep := e.run(); rep != (PollReport{Skipped: 2}) {
		t.Errorf("relatório = %+v, want {Skipped:2}", rep)
	}
	if e.reader.Calls() != 0 || e.dec.Calls() != 0 {
		t.Errorf("read/decrypt calls = %d/%d, want 0/0", e.reader.Calls(), e.dec.Calls())
	}
	if got := e.provs.Calls(); got != 1 {
		t.Errorf("consultas de provedor = %d, want 1 (cache da rodada)", got)
	}
	e.requireNoStateChange()
}

// TestPoller_ProvedorInativo_PulaSemLer: chave de provedor inativo não é lida
// (mesmo com leitor no host e janela esgotada) e conta como pulada; as chaves
// do provedor ativo da mesma rodada seguem normalmente.
func TestPoller_ProvedorInativo_PulaSemLer(t *testing.T) {
	until := pollNow.Add(time.Hour)
	reset := pollNow.Add(2 * time.Hour)
	keys := []domain.ProviderKey{
		pollKey(34, pollProvInactive, domain.KeyStatusEnabled, "", nil, 0, 0),
		pollKey(35, pollProvInactive, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 0, 0),
		pollKey(36, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0),
	}
	e := newPollEnv(t, keys)
	for _, id := range []domain.ID{34, 35, 36} {
		e.reader.snaps[id] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
	}

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1, Skipped: 2}) {
		t.Errorf("relatório = %+v, want {Read:1 Disabled:1 Skipped:2}", rep)
	}
	if e.reader.Calls() != 1 || e.dec.Calls() != 1 {
		t.Errorf("read/decrypt calls = %d/%d, want 1/1 (só a chave do provedor ativo)", e.reader.Calls(), e.dec.Calls())
	}
	d, _ := e.deps.snapshot()
	if len(d) != 1 || d[0].keyID != 36 {
		t.Errorf("desativações = %+v, want só a chave 36", d)
	}
	if _, ok := e.view.Get(34); ok {
		t.Error("chave de provedor inativo não deveria chegar à view")
	}
}

// TestPoller_SemLeitor_ZeroLeituras: serviço montado sem leitor → tudo pulado.
func TestPoller_SemLeitor_ZeroLeituras(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(33, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.svc.reader = nil
	if rep := e.run(); rep != (PollReport{Skipped: 1}) {
		t.Errorf("relatório = %+v, want {Skipped:1}", rep)
	}
	if e.reader.Calls() != 0 || e.dec.Calls() != 0 {
		t.Errorf("read/decrypt calls = %d/%d, want 0/0", e.reader.Calls(), e.dec.Calls())
	}
	e.requireNoStateChange()
}

// TestPoller_OutrosMotivos_NuncaAjustam: manual_disabled nem é lida; chaves
// auto-desativadas por auth_failed, rate_limited, error_threshold ou sem motivo
// são lidas (alimentam a view) mas nunca ajustadas — com a janela esgotada ou
// renovada.
func TestPoller_OutrosMotivos_NuncaAjustam(t *testing.T) {
	until := pollNow.Add(time.Hour)
	cases := []struct {
		name  string
		key   domain.ProviderKey
		reads int
	}{
		{"manual_disabled", pollKey(40, pollProvZai, domain.KeyStatusManualDisabled, domain.ReasonManual, nil, 0, 0), 0},
		{"auth_failed", pollKey(41, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonAuthFailed, &until, 0, 0), 1},
		{"rate_limited", pollKey(42, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonRateLimited, &until, 0, 0), 1},
		{"error_threshold", pollKey(43, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonErrorThreshold, &until, 0, 0), 1},
		// Cota mensal da assinatura (#72): a data é a renovação do plano, que a
		// leitura não vê — nem janela esgotada nem renovada a mudam.
		{"quota_monthly", pollKey(45, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaMonthly, &until, 0, 0), 1},
		{"sem motivo", pollKey(44, pollProvZai, domain.KeyStatusAutoDisabled, "", &until, 0, 0), 1},
	}
	snaps := []struct {
		name string
		snap *domain.QuotaSnapshot
	}{
		{"janela esgotada", pollSnap(pollWindow(domain.QuotaWindow5h, 100, pollNow.Add(2*time.Hour)))},
		{"janela renovada", pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))},
	}
	for _, s := range snaps {
		for _, tc := range cases {
			t.Run(s.name+"/"+tc.name, func(t *testing.T) {
				e := newPollEnv(t, []domain.ProviderKey{tc.key})
				e.reader.snaps[tc.key.ID] = s.snap

				want := PollReport{Read: tc.reads}
				if tc.reads == 0 {
					want.Skipped = 1
				}
				if rep := e.run(); rep != want {
					t.Errorf("relatório = %+v, want %+v", rep, want)
				}
				if got := e.reader.Calls(); got != tc.reads {
					t.Errorf("leituras = %d, want %d", got, tc.reads)
				}
				e.requireNoStateChange()
				if _, ok := e.view.Get(tc.key.ID); ok != (tc.reads == 1) {
					t.Errorf("view recebeu a leitura = %v, want %v", ok, tc.reads == 1)
				}
			})
		}
	}
}

// -----------------------------------------------------------------------------
// Conta sem plano de código (#60): leitura no_plan
// -----------------------------------------------------------------------------

// noPlanErr é o erro positivo "conta sem plano de código" devolvido pelo leitor.
func noPlanErr(source string) error {
	return &domain.QuotaError{Kind: domain.QuotaErrNoPlan, Source: source, Status: 200, Msg: "conta sem plano de código no provedor " + fakeSecret}
}

// setNoPlanDisabled reflete, na fonte de chaves, o que o banco teria depois da
// desativação por no_plan: auto_disabled, motivo no_plan, sem data.
func setNoPlanDisabled(e *pollEnv, id domain.ID) {
	reason := domain.ReasonNoPlan
	for i := range e.keys.keys {
		if e.keys.keys[i].ID == id {
			e.keys.keys[i].Status = domain.KeyStatusAutoDisabled
			e.keys.keys[i].DisabledReason = &reason
			e.keys.keys[i].DisabledUntil = nil
		}
	}
}

// TestPoller_NoPlan_UmaLeitura_NaoMudaEstado: a primeira leitura no_plan só
// conta — nenhuma gravação, auditoria, LRU ou métrica; o relatório a conta
// como falha de leitura (não há fotografia) e o log não expõe a msg do leitor.
func TestPoller_NoPlan_UmaLeitura_NaoMudaEstado(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(51, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[51] = noPlanErr("zai")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
	if _, ok := e.view.Get(51); ok {
		t.Error("leitura no_plan não deveria chegar à view")
	}
	logs := e.logs.String()
	if strings.Contains(logs, fakeSecret) {
		t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", logs)
	}
	for _, want := range []string{`"key_id":51`, `"kind":"no_plan"`, `"consecutive":1`} {
		if !strings.Contains(logs, want) {
			t.Errorf("log deveria conter %s; logs:\n%s", want, logs)
		}
	}
}

// TestPoller_NoPlan_DuasConsecutivas_DesativaSemRetorno: na segunda leitura
// consecutiva a chave ativa sai do pool com ApplyTestStatus(ok=false, até
// nil) — motivo no_plan, disabled_until NULL, dica própria —; conta em
// aipp_keys_disabled_total{auto} (não em aipp_quota_poll_disables_total);
// auditoria provider_key.auto_disable com trigger=quota_poll, reason=no_plan,
// source e read_at; LRU notificado. Daí em diante, ler no_plan de novo não
// grava nada: a chave foi desativada exatamente uma vez.
func TestPoller_NoPlan_DuasConsecutivas_DesativaSemRetorno(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(52, pollProvZai, domain.KeyStatusEnabled, "", nil, 3, 2)})
	e.reader.errs[52] = noPlanErr("zai")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Fatalf("rodada 2: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 0 {
		t.Errorf("desativação por no_plan não passa por Transition/Adjust: disables=%+v adjusts=%+v", d, a)
	}
	ap := e.deps.appliesSnapshot()
	if len(ap) != 1 {
		t.Fatalf("ApplyTestStatus: %d chamadas, want 1", len(ap))
	}
	got := ap[0]
	if got.keyID != 52 || got.ok || got.reason != domain.ReasonNoPlan || got.until != nil {
		t.Errorf("ApplyTestStatus = %+v, want chave 52 ok=false no_plan até NULL", got)
	}
	if got.hint == nil || *got.hint != "sem plano de código ativo no provedor" {
		t.Errorf("hint = %v, want o texto de sem plano", got.hint)
	}
	if disabled, poll := e.count.counts(); len(disabled) != 1 || disabled[0] != "auto" || poll != 0 {
		t.Errorf("métricas: keyDisabled=%v quotaPollDisable=%d, want [auto] e 0", disabled, poll)
	}
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 52 {
		t.Errorf("LRU notificado = %v, want [52]", lru)
	}

	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionAutoDisable || ev[0].keyID != 52 || ev[0].orgID != testOrg {
		t.Fatalf("auditoria = %+v, want 1 %s da chave 52", ev, routing.AuditActionAutoDisable)
	}
	for k, want := range map[string]any{
		"reason":      "no_plan",
		"trigger":     "quota_poll",
		"source":      "zai",
		"read_at":     pollNow.Format(time.RFC3339),
		"consecutive": 2,
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}
	if _, hasUntil := ev[0].meta["disabled_until"]; hasUntil {
		t.Error("evento de no_plan não deveria carregar disabled_until (não há data)")
	}

	// O que o banco devolve na rodada seguinte: auto_disabled + no_plan, sem
	// data. Ler no_plan de novo não grava nada — desativada uma vez só.
	setNoPlanDisabled(e, 52)
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	if ap := e.deps.appliesSnapshot(); len(ap) != 1 {
		t.Errorf("ApplyTestStatus acumuladas = %d, want exatamente 1", len(ap))
	}
	if ev := e.auditor.Events(); len(ev) != 1 {
		t.Errorf("eventos de auditoria acumulados = %d, want exatamente 1", len(ev))
	}
	if lru := e.lru.Disabled(); len(lru) != 1 {
		t.Errorf("LRU acumulado = %v, want exatamente 1 notificação", lru)
	}
	if strings.Contains(e.logs.String(), fakeSecret) {
		t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", e.logs.String())
	}
}

// TestPoller_NoPlan_LeituraNormalNoMeio_ZeraAContagem: no_plan, leitura
// normal, no_plan → nada; só a segunda no_plan SEGUIDA desativa.
func TestPoller_NoPlan_LeituraNormalNoMeio_ZeraAContagem(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(53, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[53] = noPlanErr("kimi")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v", rep)
	}
	delete(e.reader.errs, 53)
	e.reader.snaps[53] = pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))
	if rep := e.run(); rep != (PollReport{Read: 1}) {
		t.Fatalf("rodada 2 (normal): relatório = %+v, want {Read:1}", rep)
	}
	e.reader.errs[53] = noPlanErr("kimi")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Failed:1} (contagem recomeçou)", rep)
	}
	e.requireNoStateChange()
	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("rodada 4: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
}

// TestPoller_NoPlan_OutroErroNoMeio_ZeraAContagem: um erro de outra classe
// entre duas no_plan também encerra a sequência.
func TestPoller_NoPlan_OutroErroNoMeio_ZeraAContagem(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(54, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[54] = noPlanErr("zai")
	e.run()
	e.reader.errs[54] = &domain.QuotaError{Kind: domain.QuotaErrNetwork, Msg: "falha ao consultar a API de uso do provedor"}
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 2 (rede): relatório = %+v", rep)
	}
	e.reader.errs[54] = noPlanErr("zai")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Failed:1} (contagem recomeçou)", rep)
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_Desativada_LeituraNormal_VoltaAgora: a chave
// auto-desativada por no_plan (sem data) cuja leitura volta ao normal tem a
// data ajustada para agora com o motivo no_plan — o agendador existente a
// devolve; auditoria quota_adjust com renewed=true e previous_reason=no_plan,
// sem previous_disabled_until; sem LRU e sem métrica de desativação. Com a
// data já vencida (ajuste ainda não consumido pelo agendador), nada se
// reescreve.
func TestPoller_NoPlan_Desativada_LeituraNormal_VoltaAgora(t *testing.T) {
	reason := domain.ReasonNoPlan
	e := newPollEnv(t, []domain.ProviderKey{pollKey(55, pollProvZai, domain.KeyStatusAutoDisabled, reason, nil, 4, 4)})
	e.reader.snaps[55] = pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))

	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 1 || len(e.deps.appliesSnapshot()) != 0 {
		t.Fatalf("deps: disables=%+v adjusts=%+v applies=%+v, want só 1 ajuste", d, a, e.deps.appliesSnapshot())
	}
	if a[0].keyID != 55 || a[0].reason != domain.ReasonNoPlan || !a[0].until.Equal(pollNow) {
		t.Errorf("ajuste = %+v, want chave 55 no_plan até %v (agora)", a[0], pollNow)
	}
	if a[0].hint == nil || *a[0].hint != pollNow.Format(time.RFC3339) {
		t.Errorf("hint = %v, want %s", a[0].hint, pollNow.Format(time.RFC3339))
	}
	if disabled, poll := e.count.counts(); poll != 0 || len(disabled) != 0 {
		t.Errorf("devolução não deveria contar como desativação: keyDisabled=%v quotaPollDisable=%d", disabled, poll)
	}
	if lru := e.lru.Disabled(); len(lru) != 0 {
		t.Errorf("devolução não deveria tocar o LRU: %v", lru)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionQuotaAdjust || ev[0].keyID != 55 {
		t.Fatalf("auditoria = %+v, want 1 %s da chave 55", ev, routing.AuditActionQuotaAdjust)
	}
	for k, want := range map[string]any{
		"trigger":         "quota_poll",
		"reason":          "no_plan",
		"renewed":         true,
		"disabled_until":  pollNow.Format(time.RFC3339),
		"previous_reason": "no_plan",
		"source":          "zai",
		"read_at":         pollNow.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}
	if _, has := ev[0].meta["previous_disabled_until"]; has {
		t.Error("sem data anterior, não deveria haver previous_disabled_until")
	}

	// Rodada seguinte com o que o banco tem depois do ajuste: data já vencida,
	// ainda não consumida pelo agendador — nada se reescreve.
	e.keys.keys[0].DisabledUntil = timePtr(pollNow)
	if rep := e.run(); rep != (PollReport{Read: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1} (Adjusted == 0)", rep)
	}
	if _, a := e.deps.snapshot(); len(a) != 1 {
		t.Errorf("ajustes acumulados = %d, want exatamente 1", len(a))
	}
	if ev := e.auditor.Events(); len(ev) != 1 {
		t.Errorf("eventos de auditoria acumulados = %d, want exatamente 1", len(ev))
	}
}

// TestPoller_NoPlan_Desativada_LeituraNoPlan_NadaMuda: a chave já fora do
// pool por no_plan continua lida (alimentando a decisão de devolução), mas
// ler no_plan de novo não grava nada.
func TestPoller_NoPlan_Desativada_LeituraNoPlan_NadaMuda(t *testing.T) {
	reason := domain.ReasonNoPlan
	e := newPollEnv(t, []domain.ProviderKey{pollKey(56, pollProvZai, domain.KeyStatusAutoDisabled, reason, nil, 0, 0)})
	e.reader.errs[56] = noPlanErr("kimi")
	for i := 0; i < 3; i++ {
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("rodada %d: relatório = %+v, want {Read:1 Failed:1}", i+1, rep)
		}
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_Desativada_JanelaEsgotada_ViraQuotaExceeded: o plano
// voltou, mas a leitura chega com a janela esgotada — a chave NÃO volta agora:
// vira quota_exceeded com a renovação real (mesmo tratamento da espera
// progressiva após falha de parse) e o agendador a devolve na data. A rodada
// seguinte, com motivo e data já corrigidos, é no-op.
func TestPoller_NoPlan_Desativada_JanelaEsgotada_ViraQuotaExceeded(t *testing.T) {
	reset := pollNow.Add(3 * time.Hour)
	reason := domain.ReasonNoPlan
	e := newPollEnv(t, []domain.ProviderKey{pollKey(65, pollProvZai, domain.KeyStatusAutoDisabled, reason, nil, 0, 0)})
	e.reader.snaps[65] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))

	if rep := e.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 1 || len(e.deps.appliesSnapshot()) != 0 {
		t.Fatalf("deps: disables=%+v adjusts=%+v applies=%+v, want só 1 ajuste", d, a, e.deps.appliesSnapshot())
	}
	if a[0].reason != domain.ReasonQuotaExceeded || !a[0].until.Equal(reset) {
		t.Errorf("ajuste = %+v, want quota_exceeded até %v", a[0], reset)
	}
	if disabled, poll := e.count.counts(); poll != 0 || len(disabled) != 0 {
		t.Errorf("ajuste não deveria contar como desativação: keyDisabled=%v quotaPollDisable=%d", disabled, poll)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionQuotaAdjust {
		t.Fatalf("auditoria = %+v, want 1 %s", ev, routing.AuditActionQuotaAdjust)
	}
	for k, want := range map[string]any{
		"reason":          "quota_exceeded",
		"renewed":         false,
		"previous_reason": "no_plan",
		"disabled_until":  reset.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}

	// Rodada seguinte: o banco já tem quota_exceeded + a renovação real.
	qr := domain.ReasonQuotaExceeded
	e.keys.keys[0].DisabledReason = &qr
	e.keys.keys[0].DisabledUntil = timePtr(reset)
	if rep := e.run(); rep != (PollReport{Read: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1} (no-op)", rep)
	}
	if _, a := e.deps.snapshot(); len(a) != 1 {
		t.Errorf("ajustes acumulados = %d, want exatamente 1", len(a))
	}
}

// -----------------------------------------------------------------------------
// Conversão: auto-desativada por cota/espera de parse com retorno agendado
// (o buraco real das chaves Z.ai 4, 5 e 15: o agendador as devolvia ao pool
// sem plano na data e só duas rodadas depois elas saíam de novo)
// -----------------------------------------------------------------------------

// TestPoller_NoPlan_ConverteQuotaExceeded_SemRetorno: auto_disabled por
// quota_exceeded com data FUTURA e leitura no_plan — uma leitura não basta;
// na segunda a chave é convertida para no_plan com disabled_until NULL (o
// agendador não a devolve mais), com métrica, auditoria levando o motivo e a
// data anteriores, e LRU notificado. Na rodada seguinte, nada muda.
func TestPoller_NoPlan_ConverteQuotaExceeded_SemRetorno(t *testing.T) {
	until := pollNow.Add(time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(71, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 5, 5)})
	e.reader.errs[71] = noPlanErr("zai")

	// Uma leitura só: continua quota_exceeded com a data agendada.
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Fatalf("rodada 2: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 0 {
		t.Errorf("conversão não passa por Transition/Adjust: disables=%+v adjusts=%+v", d, a)
	}
	ap := e.deps.appliesSnapshot()
	if len(ap) != 1 {
		t.Fatalf("ApplyTestStatus: %d chamadas, want 1", len(ap))
	}
	if ap[0].keyID != 71 || ap[0].ok || ap[0].reason != domain.ReasonNoPlan || ap[0].until != nil {
		t.Errorf("ApplyTestStatus = %+v, want chave 71 ok=false no_plan até NULL", ap[0])
	}
	if ap[0].hint == nil || *ap[0].hint != noPlanHint {
		t.Errorf("hint = %v, want %q", ap[0].hint, noPlanHint)
	}
	if disabled, poll := e.count.counts(); len(disabled) != 1 || disabled[0] != "auto" || poll != 0 {
		t.Errorf("métricas: keyDisabled=%v quotaPollDisable=%d, want [auto] e 0", disabled, poll)
	}
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 71 {
		t.Errorf("LRU notificado = %v, want [71]", lru)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionAutoDisable || ev[0].keyID != 71 {
		t.Fatalf("auditoria = %+v, want 1 %s da chave 71", ev, routing.AuditActionAutoDisable)
	}
	for k, want := range map[string]any{
		"reason":                  "no_plan",
		"trigger":                 "quota_poll",
		"source":                  "zai",
		"read_at":                 pollNow.Format(time.RFC3339),
		"consecutive":             2,
		"previous_reason":         "quota_exceeded",
		"previous_disabled_until": until.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}

	// O banco agora tem no_plan sem data: a terceira rodada não grava nada.
	setNoPlanDisabled(e, 71)
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	if ap := e.deps.appliesSnapshot(); len(ap) != 1 {
		t.Errorf("ApplyTestStatus acumuladas = %d, want exatamente 1", len(ap))
	}
	if ev := e.auditor.Events(); len(ev) != 1 {
		t.Errorf("eventos de auditoria acumulados = %d, want exatamente 1", len(ev))
	}
	if lru := e.lru.Disabled(); len(lru) != 1 {
		t.Errorf("LRU acumulado = %v, want exatamente 1 notificação", lru)
	}
}

// TestPoller_NoPlan_ConverteParseFailedRetry: a espera progressiva após falha
// de parse também é convertida para no_plan sem retorno agendado.
func TestPoller_NoPlan_ConverteParseFailedRetry(t *testing.T) {
	until := pollNow.Add(30 * time.Minute)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(72, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonParseFailedRetry, &until, 2, 2)})
	e.reader.errs[72] = noPlanErr("kimi")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v", rep)
	}
	e.requireNoStateChange()
	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Fatalf("rodada 2: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	ap := e.deps.appliesSnapshot()
	if len(ap) != 1 || ap[0].keyID != 72 || ap[0].reason != domain.ReasonNoPlan || ap[0].until != nil {
		t.Fatalf("ApplyTestStatus = %+v, want 1 conversão no_plan até NULL", ap)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].meta["previous_reason"] != "parse_failed_retry" || ev[0].meta["previous_disabled_until"] != until.Format(time.RFC3339) {
		t.Errorf("auditoria = %+v, want previous_reason=parse_failed_retry e a data anterior", ev)
	}
}

// TestPoller_NoPlan_Conversao_InterruptorDesligado: com o interruptor
// desligado, nem a desativação nem a CONVERSÃO acontecem.
func TestPoller_NoPlan_Conversao_InterruptorDesligado(t *testing.T) {
	until := pollNow.Add(time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(73, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 0, 0)})
	e.reader.errs[73] = noPlanErr("zai")
	e.poller = e.newPoller(PollerConfig{}, e.lru, e.auditor, WithPollerNoPlanDisable(false))

	for i := 0; i < 3; i++ {
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("rodada %d: relatório = %+v, want {Read:1 Failed:1}", i+1, rep)
		}
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_Conversao_StatusMudouNaRodada: a listagem mostrava
// quota_exceeded, mas o estado atual é manual_disabled — nada é sobrescrito.
func TestPoller_NoPlan_Conversao_StatusMudouNaRodada(t *testing.T) {
	until := pollNow.Add(time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(74, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 0, 0)})
	e.reader.errs[74] = noPlanErr("zai")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v", rep)
	}
	e.keys.getStatus = map[domain.ID]domain.KeyStatus{74: domain.KeyStatusManualDisabled}
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_Conversao_JaEraNoPlan: a listagem mostrava quota_exceeded
// mas o estado atual JÁ é no_plan (outra réplica converteu) — idempotente:
// nenhuma gravação, auditoria ou métrica, e a rodada conta como lida.
func TestPoller_NoPlan_Conversao_JaEraNoPlan(t *testing.T) {
	until := pollNow.Add(time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(75, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 0, 0)})
	e.reader.errs[75] = noPlanErr("zai")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v", rep)
	}
	e.keys.getReason = map[domain.ID]domain.KeyDisabledReason{75: domain.ReasonNoPlan}
	if rep := e.run(); rep != (PollReport{Read: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1} (idempotente)", rep)
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_OutrosMotivosNaoViramNoPlan: chave auto-desativada por
// motivo FORA da regra (auth_failed, rate_limited, error_threshold) que lê
// no_plan mantém o motivo e a data — nunca é convertida. quota_exceeded e
// parse_failed_retry têm o caminho próprio (conversão, testes abaixo).
func TestPoller_NoPlan_OutrosMotivosNaoViramNoPlan(t *testing.T) {
	until := pollNow.Add(time.Hour)
	for name, key := range map[string]domain.ProviderKey{
		"auth_failed":     pollKey(57, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonAuthFailed, nil, 0, 0),
		"rate_limited":    pollKey(58, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonRateLimited, &until, 0, 0),
		"error_threshold": pollKey(66, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonErrorThreshold, &until, 0, 0),
	} {
		t.Run(name, func(t *testing.T) {
			e := newPollEnv(t, []domain.ProviderKey{key})
			e.reader.errs[key.ID] = noPlanErr("zai")
			for i := 0; i < 3; i++ {
				if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
					t.Errorf("rodada %d: relatório = %+v, want {Read:1 Failed:1}", i+1, rep)
				}
			}
			e.requireNoStateChange()
		})
	}
}

// TestPoller_NoPlan_ManualDisabled_NaoELida: chave manual_disabled nem é lida,
// mesmo que o leitor dissesse no_plan — nunca é tocada.
func TestPoller_NoPlan_ManualDisabled_NaoELida(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(59, pollProvZai, domain.KeyStatusManualDisabled, domain.ReasonManual, nil, 0, 0)})
	e.reader.errs[59] = noPlanErr("zai")
	if rep := e.run(); rep != (PollReport{Skipped: 1}) {
		t.Errorf("relatório = %+v, want {Skipped:1}", rep)
	}
	if e.reader.Calls() != 0 || e.dec.Calls() != 0 {
		t.Errorf("read/decrypt calls = %d/%d, want 0/0", e.reader.Calls(), e.dec.Calls())
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_InterruptorDesligado: com WithPollerNoPlanDisable(false) a
// chave ativa nunca sai do pool por no_plan, em nenhuma rodada; a devolução
// quando o plano volta (e as proteções de ativação, fora do poller) continua.
func TestPoller_NoPlan_InterruptorDesligado(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(60, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[60] = noPlanErr("zai")
	e.poller = e.newPoller(PollerConfig{}, e.lru, e.auditor, WithPollerNoPlanDisable(false))

	for i := 0; i < 4; i++ {
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("rodada %d: relatório = %+v, want {Read:1 Failed:1}", i+1, rep)
		}
	}
	e.requireNoStateChange()

	// Devolução com o interruptor desligado: chave no_plan (desativada pelo
	// teste de chaves, por exemplo) cujo plano voltou sai pelo agendador.
	reason := domain.ReasonNoPlan
	e2 := newPollEnv(t, []domain.ProviderKey{pollKey(61, pollProvZai, domain.KeyStatusAutoDisabled, reason, nil, 0, 0)})
	e2.poller = e2.newPoller(PollerConfig{}, e2.lru, e2.auditor, WithPollerNoPlanDisable(false))
	e2.reader.snaps[61] = pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))
	if rep := e2.run(); rep != (PollReport{Read: 1, Adjusted: 1}) {
		t.Errorf("devolução: relatório = %+v, want {Read:1 Adjusted:1}", rep)
	}
	if _, a := e2.deps.snapshot(); len(a) != 1 || a[0].reason != domain.ReasonNoPlan {
		t.Errorf("ajustes = %+v, want 1 ajuste no_plan", a)
	}
}

// TestPoller_NoPlan_StatusMudouNaRodada_NaoSobrescreve: ApplyTestStatus não
// tem CAS — se a chave deixou de estar ativa entre a listagem e a gravação
// (disable manual durante a rodada), o poller não escreve por cima.
func TestPoller_NoPlan_StatusMudouNaRodada_NaoSobrescreve(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(62, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[62] = noPlanErr("zai")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v", rep)
	}
	e.keys.getStatus = map[domain.ID]domain.KeyStatus{62: domain.KeyStatusManualDisabled}
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
	if !strings.Contains(e.logs.String(), "status changed during the round") {
		t.Errorf("esperava o rastro da decisão; logs:\n%s", e.logs.String())
	}
}

// TestPoller_NoPlan_RecargaFalha_NaoDesativa: sem conseguir recarregar a
// chave não se grava às cegas; a contagem segue e a rodada seguinte desativa.
func TestPoller_NoPlan_RecargaFalha_NaoDesativa(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(63, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[63] = noPlanErr("zai")
	e.run()
	e.keys.getErr = errors.New("db down")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
	e.keys.getErr = nil
	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	if ap := e.deps.appliesSnapshot(); len(ap) != 1 {
		t.Errorf("ApplyTestStatus acumuladas = %d, want 1", len(ap))
	}
}

// TestPoller_NoPlan_ErroDeGravacao_SemEfeitos: ApplyTestStatus falhando conta
// como falha e não emite auditoria, LRU nem métrica — a chave pode ainda estar
// ativa; a rodada seguinte tenta de novo.
func TestPoller_NoPlan_ErroDeGravacao_SemEfeitos(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(64, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.errs[64] = noPlanErr("zai")
	e.run()
	e.deps.applyErr = errors.New("update failed")
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 2: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
	e.deps.applyErr = nil
	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 64 {
		t.Errorf("LRU = %v, want [64]", lru)
	}
}

// -----------------------------------------------------------------------------
// Concorrência, relatório e robustez
// -----------------------------------------------------------------------------

// TestPoller_ConcurrencyBounded: com 10 chaves e Concurrency 2, exatamente 2
// leituras chegam a correr ao mesmo tempo — nunca mais.
func TestPoller_ConcurrencyBounded(t *testing.T) {
	var keys []domain.ProviderKey
	for id := 1; id <= 10; id++ {
		keys = append(keys, pollKey(domain.ID(id), pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0))
	}
	e := newPollEnv(t, keys)
	e.poller = e.newPoller(PollerConfig{Concurrency: 2}, e.lru, e.auditor)
	e.reader.gate = make(chan struct{})
	e.reader.arrived = make(chan struct{}, len(keys))

	done := make(chan struct{})
	var rep PollReport
	go func() {
		rep, _ = e.poller.RunOnce(context.Background())
		close(done)
	}()

	// Duas leituras chegam ao leitor e ficam presas no portão.
	for i := 0; i < 2; i++ {
		select {
		case <-e.reader.arrived:
		case <-time.After(2 * time.Second):
			t.Fatal("menos de 2 leituras simultâneas: o semáforo não liberou a concorrência configurada")
		}
	}
	// Tempo para uma eventual terceira leitura (semáforo frouxo) aparecer.
	time.Sleep(50 * time.Millisecond)
	if got := e.reader.MaxInFlight(); got != 2 {
		t.Errorf("leituras simultâneas = %d, want exatamente 2", got)
	}

	close(e.reader.gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunOnce não terminou")
	}
	if got := e.reader.MaxInFlight(); got != 2 {
		t.Errorf("pico de leituras simultâneas = %d, want 2", got)
	}
	if got := e.reader.Calls(); got != 10 {
		t.Errorf("leituras = %d, want 10", got)
	}
	if rep != (PollReport{Read: 10}) {
		t.Errorf("relatório = %+v, want {Read:10}", rep)
	}
}

// TestPoller_RelatorioRodadaMista: cada campo do relatório conta o que o nome
// diz numa rodada com todos os desfechos.
func TestPoller_RelatorioRodadaMista(t *testing.T) {
	reset, until := pollNow.Add(2*time.Hour), pollNow.Add(time.Hour)
	keys := []domain.ProviderKey{
		pollKey(41, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0),                                 // esgotada → desativa
		pollKey(42, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0),                                 // folgada → só leitura
		pollKey(43, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 5, 5), // renovada → ajuste
		pollKey(44, pollProvZai, domain.KeyStatusManualDisabled, domain.ReasonManual, nil, 0, 0),         // pulada
		pollKey(45, pollProvOther, domain.KeyStatusEnabled, "", nil, 0, 0),                               // sem leitor → pulada
		pollKey(46, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0),                                 // leitura falha
		pollKey(47, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonAuthFailed, &until, 0, 0),    // lida, nunca ajustada
	}
	e := newPollEnv(t, keys)
	e.reader.snaps[41] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
	e.reader.snaps[47] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
	e.reader.errs[46] = &domain.QuotaError{Kind: domain.QuotaErrNetwork, Source: "zai"}

	rep := e.run()
	if want := (PollReport{Read: 5, Disabled: 1, Adjusted: 1, Skipped: 2, Failed: 1}); rep != want {
		t.Errorf("relatório = %+v, want %+v", rep, want)
	}
	if got := e.reader.Calls(); got != 5 {
		t.Errorf("leituras = %d, want 5 (puladas não são lidas)", got)
	}
	d, a := e.deps.snapshot()
	if len(d) != 1 || d[0].keyID != 41 || len(a) != 1 || a[0].keyID != 43 {
		t.Errorf("deps: disables=%+v adjusts=%+v, want [41] [43]", d, a)
	}
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 41 {
		t.Errorf("LRU disabled = %v, want [41]", lru)
	}
	if _, poll := e.count.counts(); poll != 1 {
		t.Errorf("quotaPollDisable = %d, want 1", poll)
	}
	// As chaves são processadas em paralelo: a ordem dos eventos não é
	// determinística — a asserção é por chave.
	actions := map[domain.ID]string{}
	for _, ev := range e.auditor.Events() {
		actions[ev.keyID] = ev.action
	}
	if len(actions) != 2 || actions[41] != routing.AuditActionAutoDisable || actions[43] != routing.AuditActionQuotaAdjust {
		t.Errorf("auditoria = %v, want auto_disable(41) + quota_adjust(43)", actions)
	}
}

// TestPoller_LRUAuditorOpcionais: LRU e auditor nil não pânica e não impede a
// desativação.
func TestPoller_LRUAuditorOpcionais(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(51, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.snaps[51] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, pollNow.Add(time.Hour)))
	e.poller = e.newPoller(PollerConfig{}, nil, nil)

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	if d, _ := e.deps.snapshot(); len(d) != 1 {
		t.Errorf("desativações = %+v, want 1", d)
	}
	if _, poll := e.count.counts(); poll != 1 {
		t.Errorf("quotaPollDisable = %d, want 1", poll)
	}
}

// TestPoller_LRUFalhaNaoDerrubaDesativacao: erro do LRU depois da transição
// persistida só loga — desativação, métrica e auditoria já aconteceram.
func TestPoller_LRUFalhaNaoDerrubaDesativacao(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(52, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.reader.snaps[52] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, pollNow.Add(time.Hour)))
	e.lru.err = errors.New("lru down")
	e.auditor.err = errors.New("audit down")

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Errorf("relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	if d, _ := e.deps.snapshot(); len(d) != 1 {
		t.Errorf("desativações = %+v, want 1", d)
	}
	if _, poll := e.count.counts(); poll != 1 {
		t.Errorf("quotaPollDisable = %d, want 1", poll)
	}
	logs := e.logs.String()
	for _, want := range []string{"LRUStore.OnKeyDisabled failed", "audit append failed"} {
		if !strings.Contains(logs, want) {
			t.Errorf("esperava log %q; logs:\n%s", want, logs)
		}
	}
}

// TestPoller_ErroDeGravacao_ContaFalhaSemEfeitos: falha ao gravar a transição
// não emite métrica, não audita e não toca o LRU — o estado não mudou.
func TestPoller_ErroDeGravacao_ContaFalhaSemEfeitos(t *testing.T) {
	reset := pollNow.Add(time.Hour)
	t.Run("desativação", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{pollKey(53, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
		e.reader.snaps[53] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
		e.deps.transErr = errors.New("db down")
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Failed:1}", rep)
		}
		e.requireNoStateChange()
	})
	t.Run("ajuste", func(t *testing.T) {
		// Data provisória DIFERENTE da renovação lida: só assim o ajuste é
		// tentado (já igual seria no-op) e o erro de gravação entra em cena.
		until := pollNow.Add(30 * time.Minute)
		e := newPollEnv(t, []domain.ProviderKey{pollKey(54, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaExceeded, &until, 0, 0)})
		e.reader.snaps[54] = pollSnap(pollWindow(domain.QuotaWindow5h, 100, reset))
		e.deps.adjustErr = errors.New("db down")
		if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
			t.Errorf("relatório = %+v, want {Read:1 Failed:1}", rep)
		}
		e.requireNoStateChange()
	})
}

// TestPoller_ProvedorNaoCarregado_ContaFalha: sem provedor não há como saber
// se há leitor — a chave conta como falha, não é lida e fica como está.
func TestPoller_ProvedorNaoCarregado_ContaFalha(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(61, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.provs.err = errors.New("db down")
	if rep := e.run(); rep != (PollReport{Failed: 1}) {
		t.Errorf("relatório = %+v, want {Failed:1}", rep)
	}
	if e.reader.Calls() != 0 || e.dec.Calls() != 0 {
		t.Errorf("read/decrypt calls = %d/%d, want 0/0", e.reader.Calls(), e.dec.Calls())
	}
	e.requireNoStateChange()
}

// TestPoller_ListAllFalha: erro estrutural aborta a rodada e volta envolvido.
func TestPoller_ListAllFalha(t *testing.T) {
	e := newPollEnv(t, nil)
	e.keys.listErr = errors.New("db down")
	rep, err := e.poller.RunOnce(context.Background())
	if !errors.Is(err, e.keys.listErr) {
		t.Fatalf("err = %v, want envolvendo o original", err)
	}
	if rep != (PollReport{}) {
		t.Errorf("relatório = %+v, want vazio", rep)
	}
	if e.reader.Calls() != 0 {
		t.Errorf("leituras = %d, want 0", e.reader.Calls())
	}
}

// TestPoller_ConfigDefaults: valores não positivos recebem 5m e 4; logger nil
// vira descarte explícito (nunca slog.Default()).
func TestPoller_ConfigDefaults(t *testing.T) {
	e := newPollEnv(t, nil)
	for _, tc := range []struct {
		cfg         PollerConfig
		interval    time.Duration
		concurrency int
	}{
		{PollerConfig{}, DefaultPollInterval, DefaultPollConcurrency},
		{PollerConfig{Interval: -time.Minute, Concurrency: -1}, DefaultPollInterval, DefaultPollConcurrency},
		{PollerConfig{Interval: time.Minute, Concurrency: 2}, time.Minute, 2},
	} {
		p := e.newPoller(tc.cfg, nil, nil)
		if p.interval != tc.interval || p.concurrency != tc.concurrency {
			t.Errorf("cfg %+v → interval=%v concurrency=%d, want %v/%d", tc.cfg, p.interval, p.concurrency, tc.interval, tc.concurrency)
		}
	}
	p := NewPoller(e.svc, e.keys, e.provs, e.deps, nil, nil, testOrg, PollerConfig{}, nil)
	if p.logger == nil || p.count.keyDisabled == nil || p.count.quotaPollDisable == nil {
		t.Error("NewPoller com logger nil deveria ter logger de descarte e contadores de produção")
	}
}

// TestPoller_ReadTimeoutOption: o teto por leitura do poller chega ao leitor
// como deadline; sem a opção vale o timeout do serviço.
func TestPoller_ReadTimeoutOption(t *testing.T) {
	t.Run("com teto", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{pollKey(62, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
		e.poller = e.newPoller(PollerConfig{}, e.lru, e.auditor, WithPollerReadTimeout(time.Second))
		e.run()
		dl, ok := e.reader.Deadline()
		remaining := time.Until(dl)
		if !ok || remaining <= 0 || remaining > time.Second {
			t.Errorf("deadline do leitor faltava %v (has %v), want ≤ 1s", remaining, ok)
		}
	})
	t.Run("sem teto vale o do serviço", func(t *testing.T) {
		e := newPollEnv(t, []domain.ProviderKey{pollKey(62, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
		e.run()
		dl, ok := e.reader.Deadline()
		remaining := time.Until(dl)
		if !ok || remaining <= time.Second {
			t.Errorf("deadline do leitor faltava %v (has %v), want o timeout do serviço (%v)", remaining, ok, cfgDefaultTout)
		}
	})
}

// -----------------------------------------------------------------------------
// Lifecycle
// -----------------------------------------------------------------------------

// TestPoller_Start_RodadaImediataETickerEParada: Start roda uma rodada
// imediatamente, segue no ticker e retorna quando o contexto é cancelado.
func TestPoller_Start_RodadaImediataETickerEParada(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(71, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	e.poller = e.newPoller(PollerConfig{Interval: 20 * time.Millisecond}, e.lru, e.auditor)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		e.poller.Start(ctx)
		close(done)
	}()

	waitFor(t, "rodada imediata", 2*time.Second, func() bool { return e.reader.Calls() >= 1 })
	waitFor(t, "rodadas do ticker", 2*time.Second, func() bool { return e.reader.Calls() >= 3 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start não retornou após o cancelamento")
	}

	for _, want := range []string{"quota poller started", "quota poller stopped"} {
		if !strings.Contains(e.logs.String(), want) {
			t.Errorf("esperava log %q; logs:\n%s", want, e.logs.String())
		}
	}
}

// TestPoller_Start_ContextoJaCancelado: com o contexto já cancelado a rodada
// imediata não faz nada, o cancelamento não é avisado como falha e o loop
// termina sem pânico.
func TestPoller_Start_ContextoJaCancelado(t *testing.T) {
	e := newPollEnv(t, []domain.ProviderKey{pollKey(72, pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0)})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		e.poller.Start(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start não retornou com contexto já cancelado")
	}
	if e.reader.Calls() != 0 {
		t.Errorf("leituras = %d, want 0", e.reader.Calls())
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "quota poller stopped") {
		t.Errorf("esperava log de parada; logs:\n%s", logs)
	}
	if strings.Contains(logs, "quota poll round failed") {
		t.Errorf("cancelamento não deveria ser logado como falha da rodada; logs:\n%s", logs)
	}
}

// TestPoller_CancelamentoNoMeioDaRodada: cancelar com uma leitura em voo
// não inicia as demais; a rodada devolve o relatório parcial e o erro do
// contexto, depois que a leitura em voo termina.
func TestPoller_CancelamentoNoMeioDaRodada(t *testing.T) {
	var keys []domain.ProviderKey
	for id := 1; id <= 3; id++ {
		keys = append(keys, pollKey(domain.ID(id), pollProvZai, domain.KeyStatusEnabled, "", nil, 0, 0))
	}
	e := newPollEnv(t, keys)
	e.poller = e.newPoller(PollerConfig{Concurrency: 1}, e.lru, e.auditor)
	e.reader.gate = make(chan struct{})
	e.reader.arrived = make(chan struct{}, len(keys))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		rep PollReport
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		rep, err := e.poller.RunOnce(ctx)
		resCh <- result{rep, err}
	}()

	select {
	case <-e.reader.arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("primeira leitura não começou")
	}
	cancel() // a leitura em voo segue presa no portão; as outras não podem começar
	close(e.reader.gate)

	select {
	case res := <-resCh:
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", res.err)
		}
		if res.rep != (PollReport{Read: 1}) {
			t.Errorf("relatório = %+v, want {Read:1} (parcial)", res.rep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunOnce não terminou após o cancelamento")
	}
	if got := e.reader.Calls(); got != 1 {
		t.Errorf("leituras = %d, want 1 (nenhuma iniciada depois do cancelamento)", got)
	}
}

// -----------------------------------------------------------------------------
// Cota mensal da assinatura (#72): quota_monthly não é ajustado pelo poller,
// mas continua sujeito à conversão para no_plan.
// -----------------------------------------------------------------------------

// TestPoller_QuotaMonthly_NuncaAjusta: chave auto-desativada por cota mensal
// da assinatura — com a data futura (renovação do plano) e também já vencida,
// caso em que a regra do quota_exceeded moveria a data para agora — não tem
// data nem motivo alterados, seja a leitura com janela esgotada, renovada ou
// sem fotografia. O agendador, não o poller, devolve a chave na data.
func TestPoller_QuotaMonthly_NuncaAjusta(t *testing.T) {
	snaps := []struct {
		name string
		snap *domain.QuotaSnapshot
	}{
		{"janela esgotada", pollSnap(pollWindow(domain.QuotaWindow5h, 100, pollNow.Add(2*time.Hour)))},
		{"janela renovada", pollSnap(pollWindow(domain.QuotaWindow5h, 10, pollNow.Add(time.Hour)))},
		{"sem fotografia", nil},
	}
	untils := []struct {
		name  string
		until time.Time
	}{
		{"data futura (renovação do plano)", pollNow.Add(5 * 24 * time.Hour)},
		{"data já vencida", pollNow.Add(-time.Hour)},
	}
	for _, s := range snaps {
		for _, u := range untils {
			t.Run(s.name+"/"+u.name, func(t *testing.T) {
				e := newPollEnv(t, []domain.ProviderKey{pollKey(80, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaMonthly, timePtr(u.until), 5, 5)})
				if s.snap != nil {
					e.reader.snaps[80] = s.snap
				}

				if rep := e.run(); rep != (PollReport{Read: 1}) {
					t.Errorf("relatório = %+v, want {Read:1}", rep)
				}
				e.requireNoStateChange()
			})
		}
	}
}

// TestPoller_QuotaMonthly_LeituraNoPlan_ContinuaContando: a conta sem plano
// continua valendo para a chave quota_monthly — a primeira leitura no_plan só
// conta (como nas demais chaves elegíveis), sem gravação.
func TestPoller_QuotaMonthly_LeituraNoPlan_ContinuaContando(t *testing.T) {
	until := pollNow.Add(5 * 24 * time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(81, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaMonthly, &until, 5, 5)})
	e.reader.errs[81] = noPlanErr("kimi")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()
}

// TestPoller_NoPlan_ConverteQuotaMonthly: na segunda leitura no_plan
// consecutiva, a chave desativada por cota mensal com retorno agendado vira
// no_plan sem data — o agendador não a devolve ao pool sem plano na
// renovação. A auditoria leva o motivo e a data anteriores.
func TestPoller_NoPlan_ConverteQuotaMonthly(t *testing.T) {
	until := pollNow.Add(5 * 24 * time.Hour)
	e := newPollEnv(t, []domain.ProviderKey{pollKey(82, pollProvZai, domain.KeyStatusAutoDisabled, domain.ReasonQuotaMonthly, &until, 5, 5)})
	e.reader.errs[82] = noPlanErr("kimi")

	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Fatalf("rodada 1: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	e.requireNoStateChange()

	if rep := e.run(); rep != (PollReport{Read: 1, Disabled: 1}) {
		t.Fatalf("rodada 2: relatório = %+v, want {Read:1 Disabled:1}", rep)
	}
	d, a := e.deps.snapshot()
	if len(d) != 0 || len(a) != 0 {
		t.Errorf("conversão não passa por Transition/Adjust: disables=%+v adjusts=%+v", d, a)
	}
	ap := e.deps.appliesSnapshot()
	if len(ap) != 1 || ap[0].keyID != 82 || ap[0].ok || ap[0].reason != domain.ReasonNoPlan || ap[0].until != nil {
		t.Fatalf("ApplyTestStatus = %+v, want 1 conversão da chave 82 para no_plan até NULL", ap)
	}
	if ap[0].hint == nil || *ap[0].hint != noPlanHint {
		t.Errorf("hint = %v, want %q", ap[0].hint, noPlanHint)
	}
	if lru := e.lru.Disabled(); len(lru) != 1 || lru[0] != 82 {
		t.Errorf("LRU notificado = %v, want [82]", lru)
	}
	ev := e.auditor.Events()
	if len(ev) != 1 || ev[0].action != routing.AuditActionAutoDisable || ev[0].keyID != 82 {
		t.Fatalf("auditoria = %+v, want 1 %s da chave 82", ev, routing.AuditActionAutoDisable)
	}
	for k, want := range map[string]any{
		"reason":                  "no_plan",
		"trigger":                 "quota_poll",
		"consecutive":             2,
		"previous_reason":         "quota_monthly",
		"previous_disabled_until": until.Format(time.RFC3339),
	} {
		if ev[0].meta[k] != want {
			t.Errorf("meta[%q] = %v, want %v", k, ev[0].meta[k], want)
		}
	}

	// Já no_plan: a terceira rodada não grava nada.
	setNoPlanDisabled(e, 82)
	if rep := e.run(); rep != (PollReport{Read: 1, Failed: 1}) {
		t.Errorf("rodada 3: relatório = %+v, want {Read:1 Failed:1}", rep)
	}
	if len(e.deps.appliesSnapshot()) != 1 || len(e.auditor.Events()) != 1 {
		t.Errorf("rodada 3 regravou: applies=%d eventos=%d, want 1/1", len(e.deps.appliesSnapshot()), len(e.auditor.Events()))
	}
}
