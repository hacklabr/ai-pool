package quota

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do serviço de leitura de cota (RF-14) com fontes, descriptografador,
// leitor e view falsos.
// =============================================================================

// fakeSecret é o plaintext que o descriptografador falso devolve. Os testes
// provam que ele nunca aparece em logs.
const fakeSecret = "sk-TEST-SECRET-7f3a9c"

const (
	testOrg        = domain.OrganizationID(1)
	testKeyID      = domain.ID(7)
	testProvID     = domain.ID(3)
	testHost       = "api.provider.test"
	testBaseURL    = "https://" + testHost + "/v4"
	cfgDefaultTTL  = 15 * time.Minute
	cfgDefaultTout = 8 * time.Second
)

type fakeKeySource struct {
	keys map[domain.ID]domain.ProviderKey
	err  error
}

func (f *fakeKeySource) GetByID(_ context.Context, _ domain.OrganizationID, id domain.ID) (*domain.ProviderKey, error) {
	if f.err != nil {
		return nil, f.err
	}
	k, ok := f.keys[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return &k, nil
}

func (f *fakeKeySource) ListAll(_ context.Context, _ domain.OrganizationID) ([]domain.ProviderKey, error) {
	out := make([]domain.ProviderKey, 0, len(f.keys))
	for _, k := range f.keys {
		out = append(out, k)
	}
	return out, nil
}

type fakeProviderSource struct {
	prov domain.Provider
	err  error
}

func (f *fakeProviderSource) GetByID(_ context.Context, _ domain.OrganizationID, _ domain.ID) (*domain.Provider, error) {
	if f.err != nil {
		return nil, f.err
	}
	p := f.prov
	return &p, nil
}

type fakeDecryptor struct {
	calls int
	plain []byte
	err   error
}

func (f *fakeDecryptor) Decrypt(_ context.Context, _ domain.ProviderKey) ([]byte, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	f.plain = []byte(fakeSecret)
	return f.plain, nil
}

type fakeReader struct {
	supports bool
	calls    int
	gotKey   string
	gotBase  string
	deadline time.Time
	hasDL    bool
	snap     *domain.QuotaSnapshot
	err      error
}

func (f *fakeReader) Supports(baseURL string) bool {
	return f.supports && strings.HasPrefix(baseURL, "https://"+testHost)
}

func (f *fakeReader) ReadQuota(ctx context.Context, baseURL, apiKey string) (*domain.QuotaSnapshot, error) {
	f.calls++
	f.gotKey = apiKey
	f.gotBase = baseURL
	f.deadline, f.hasDL = ctx.Deadline()
	return f.snap, f.err
}

type fakeView struct {
	mu   sync.Mutex
	puts []domain.QuotaSnapshot
	snap *domain.QuotaSnapshot
}

func (f *fakeView) Get(domain.ID) (domain.QuotaSnapshot, bool) {
	if f.snap == nil {
		return domain.QuotaSnapshot{}, false
	}
	return *f.snap, true
}

func (f *fakeView) Put(s domain.QuotaSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, s)
}

// fakeOutcomeView estende a view básica com a porta opcional de desfechos.
type fakeOutcomeView struct {
	*fakeView
	outcomes map[domain.ID]domain.QuotaOutcome
}

func (f *fakeOutcomeView) PutOutcome(keyID domain.ID, outcome domain.QuotaOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcomes[keyID] = outcome
}

func (f *fakeOutcomeView) LastOutcome(keyID domain.ID) (domain.QuotaOutcome, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	outcome, ok := f.outcomes[keyID]
	return outcome, ok
}

// fakeMetrics registra as chamadas de contagem (source, result).
type fakeMetrics struct {
	mu    sync.Mutex
	calls [][2]string
}

func (m *fakeMetrics) inc(source, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, [2]string{source, result})
}

func (m *fakeMetrics) all() [][2]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][2]string(nil), m.calls...)
}

// testEnv reúne as dependências falsas de um teste.
type testEnv struct {
	keys   *fakeKeySource
	provs  *fakeProviderSource
	dec    *fakeDecryptor
	reader *fakeReader
	view   *fakeView
	metric *fakeMetrics
	now    time.Time
	logs   *bytes.Buffer
	svc    *Service
}

// newTestEnv monta o serviço com leitor suportado por padrão.
func newTestEnv(t *testing.T, cfg Config, withView bool) *testEnv {
	t.Helper()
	e := &testEnv{
		keys: &fakeKeySource{keys: map[domain.ID]domain.ProviderKey{
			testKeyID: {ID: testKeyID, ProviderID: testProvID, OrgID: testOrg, Label: "chave teste",
				EncryptedValue: []byte("cifrado"), Status: domain.KeyStatusEnabled},
		}},
		provs: &fakeProviderSource{prov: domain.Provider{ID: testProvID, OrgID: testOrg, Slug: "zai", BaseURL: testBaseURL}},
		dec:   &fakeDecryptor{},
		reader: &fakeReader{supports: true, snap: &domain.QuotaSnapshot{
			Source: "zai", PlanLabel: "GLM Coding Lite",
			Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindow5h, UsedPct: fp(42)}},
		}},
		metric: &fakeMetrics{},
		now:    time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC),
		logs:   &bytes.Buffer{},
	}
	// view é passada como interface: nil literal (não *fakeView nil, que
	// viraria interface não-nil com ponteiro nil).
	var view domain.QuotaView
	if withView {
		e.view = &fakeView{}
		view = e.view
	}
	logger := slog.New(slog.NewJSONHandler(e.logs, nil)) // logger CRU de teste: prova que o próprio serviço não emite o segredo
	e.svc = NewService(e.keys, e.provs, e.dec, e.reader, view, cfg, logger, WithClock(func() time.Time { return e.now }))
	e.svc.count = e.metric.inc
	return e
}

// withOutcomeView troca a view do serviço por uma que implementa a extensão
// opcional, preservando a fotografia e os puts observáveis do ambiente.
func (e *testEnv) withOutcomeView() *fakeOutcomeView {
	if e.view == nil {
		e.view = &fakeView{}
	}
	outcomes := &fakeOutcomeView{fakeView: e.view, outcomes: map[domain.ID]domain.QuotaOutcome{}}
	e.svc.view = outcomes
	return outcomes
}

func fp(v float64) *float64 { return &v }

// TestService_ReadForKey_Sucesso valida o caminho feliz: carimbo da fotografia,
// view, métrica, timeout no contexto e zeroização do plaintext.
func TestService_ReadForKey_Sucesso(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, true)
	key := e.keys.keys[testKeyID]

	e.now = e.now.Add(2 * time.Hour) // relógio avança para o ReadAt
	snap, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
	if err != nil {
		t.Fatalf("ReadForKey: %v", err)
	}

	if snap.KeyID != testKeyID || snap.ProviderID != testProvID || snap.Source != "zai" || snap.PlanLabel != "GLM Coding Lite" {
		t.Errorf("fotografia mal carimbada: %+v", snap)
	}
	if !snap.ReadAt.Equal(e.now) {
		t.Errorf("ReadAt = %v, want %v (relógio injetado)", snap.ReadAt, e.now)
	}

	// Leitor recebeu o plaintext e o endereço-base; contexto com timeout.
	// O deadline do contexto usa o relógio REAL (context.WithTimeout), por
	// isso comparamos com time.Now() e não com o relógio injetado.
	if e.dec.calls != 1 || e.reader.calls != 1 {
		t.Fatalf("decrypt calls = %d, read calls = %d; want 1, 1", e.dec.calls, e.reader.calls)
	}
	if e.reader.gotKey != fakeSecret {
		t.Errorf("leitor recebeu a chave errada: %q", e.reader.gotKey)
	}
	if e.reader.gotBase != testBaseURL {
		t.Errorf("leitor recebeu baseURL %q, want %q", e.reader.gotBase, testBaseURL)
	}
	if remaining := time.Until(e.reader.deadline); !e.reader.hasDL || remaining <= 4*time.Second || remaining > 5*time.Second {
		t.Errorf("deadline do leitor faltava %v (has %v), want ~5s", remaining, e.reader.hasDL)
	}

	// View recebeu a fotografia carimbada.
	if len(e.view.puts) != 1 || e.view.puts[0].KeyID != testKeyID || !e.view.puts[0].ReadAt.Equal(e.now) {
		t.Errorf("view.puts = %+v", e.view.puts)
	}

	// Métrica: exatamente uma leitura, ok, com a origem do leitor.
	if got := e.metric.all(); len(got) != 1 || got[0] != [2]string{"zai", "ok"} {
		t.Errorf("métrica = %v, want [[zai ok]]", got)
	}

	// Plaintext zeroizado ao fim da leitura.
	for i, b := range e.dec.plain {
		if b != 0 {
			t.Fatalf("plaintext não foi zeroizado (byte %d = %#x)", i, b)
		}
	}
}

// TestService_ReadForKey_RegistraOutcomes: toda chamada concluída ao provedor
// grava sucesso (Kind vazio) ou a classe do erro, inclusive no_plan.
func TestService_ReadForKey_RegistraOutcomes(t *testing.T) {
	t.Run("sucesso", func(t *testing.T) {
		e := newTestEnv(t, Config{}, true)
		outcomes := e.withOutcomeView()
		key := e.keys.keys[testKeyID]
		if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err != nil {
			t.Fatalf("ReadForKey: %v", err)
		}
		got, ok := outcomes.LastOutcome(testKeyID)
		if !ok || got.Kind != "" || !got.At.Equal(e.now) {
			t.Errorf("outcome = (%+v, %v), want sucesso em %v", got, ok, e.now)
		}
	})

	for _, kind := range []domain.QuotaErrorKind{
		domain.QuotaErrNoPlan,
		domain.QuotaErrAuthFailed,
		domain.QuotaErrProvider,
		domain.QuotaErrMalformed,
		domain.QuotaErrNetwork,
	} {
		t.Run(string(kind), func(t *testing.T) {
			e := newTestEnv(t, Config{}, true)
			outcomes := e.withOutcomeView()
			e.reader.snap = nil
			e.reader.err = &domain.QuotaError{Kind: kind, Source: "zai"}
			key := e.keys.keys[testKeyID]
			if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err == nil {
				t.Fatal("esperava erro do leitor")
			}
			got, ok := outcomes.LastOutcome(testKeyID)
			if !ok || got.Kind != kind || !got.At.Equal(e.now) {
				t.Errorf("outcome = (%+v, %v), want %s em %v", got, ok, kind, e.now)
			}
		})
	}
}

// TestService_ReadForKey_NaoRegistraFalhaLocal: nada antes da chamada ao
// provedor substitui o desfecho da última leitura conhecida.
func TestService_ReadForKey_NaoRegistraFalhaLocal(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testEnv) error
	}{
		{"chave não encontrada", func(e *testEnv) error {
			_, err := e.svc.ReadKeyByID(context.Background(), testOrg, 999)
			return err
		}},
		{"provedor não encontrado", func(e *testEnv) error {
			e.provs.err = errors.New("not found")
			key := e.keys.keys[testKeyID]
			_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
			return err
		}},
		{"não suportado", func(e *testEnv) error {
			e.reader.supports = false
			key := e.keys.keys[testKeyID]
			_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
			return err
		}},
		{"decrypt", func(e *testEnv) error {
			e.dec.err = errors.New("decrypt failed")
			key := e.keys.keys[testKeyID]
			_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, Config{}, true)
			outcomes := e.withOutcomeView()
			if err := tc.run(e); err == nil {
				t.Fatal("esperava falha antes ou sem chamada ao provedor")
			}
			if _, ok := outcomes.LastOutcome(testKeyID); ok {
				t.Error("falha local não deveria gravar outcome")
			}
		})
	}
}

// TestService_ReadForKey_SemPortaOutcome: implementações antigas de QuotaView
// continuam válidas e o serviço simplesmente não guarda desfechos.
func TestService_ReadForKey_SemPortaOutcome(t *testing.T) {
	e := newTestEnv(t, Config{}, true)
	if _, ok := any(e.svc.view).(domain.QuotaOutcomeView); ok {
		t.Fatal("fakeView não deveria implementar QuotaOutcomeView")
	}
	key := e.keys.keys[testKeyID]
	if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err != nil {
		t.Fatalf("ReadForKey com view antiga: %v", err)
	}
	if len(e.view.puts) != 1 {
		t.Errorf("fotografia não foi guardada: %+v", e.view.puts)
	}
}

// TestService_ReadForKey_NaoSuportado prova que, sem leitor para o host, o
// serviço NÃO decifra e NÃO toca a rede — e conta not_supported.
func TestService_ReadForKey_NaoSuportado(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: cfgDefaultTout, SnapshotTTL: cfgDefaultTTL}, true)
	e.reader.supports = false
	key := e.keys.keys[testKeyID]

	_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrNotSupported {
		t.Fatalf("err = %v, want QuotaError not_supported", err)
	}
	if e.dec.calls != 0 {
		t.Errorf("decrypt foi chamado %d× no caminho não suportado; want 0", e.dec.calls)
	}
	if e.reader.calls != 0 {
		t.Errorf("rede foi tocada %d× no caminho não suportado; want 0", e.reader.calls)
	}
	if got := e.metric.all(); len(got) != 1 || got[0] != [2]string{"", "not_supported"} {
		t.Errorf("métrica = %v, want [['' not_supported]]", got)
	}
	if len(e.view.puts) != 0 {
		t.Errorf("view não deveria receber nada: %+v", e.view.puts)
	}
}

// TestService_ReadForKey_SemLeitor: reader nil também é not_supported.
func TestService_ReadForKey_SemLeitor(t *testing.T) {
	e := newTestEnv(t, Config{}, false)
	e.svc.reader = nil
	key := e.keys.keys[testKeyID]

	_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
	if kind, ok := domain.QuotaErrorKindOf(err); !ok || kind != domain.QuotaErrNotSupported {
		t.Fatalf("err = %v, want not_supported", err)
	}
	if e.dec.calls != 0 {
		t.Errorf("decrypt chamado com reader nil: %d", e.dec.calls)
	}
}

// TestService_ReadForKey_ErrosClassificados valida cada classe de erro do
// leitor: devolvida como veio, contada com a origem, sem tocar a view.
func TestService_ReadForKey_ErrosClassificados(t *testing.T) {
	for _, kind := range []domain.QuotaErrorKind{
		domain.QuotaErrAuthFailed,
		domain.QuotaErrProvider,
		domain.QuotaErrMalformed,
		domain.QuotaErrNetwork,
	} {
		t.Run(string(kind), func(t *testing.T) {
			e := newTestEnv(t, Config{ReadTimeout: cfgDefaultTout, SnapshotTTL: cfgDefaultTTL}, true)
			e.reader.snap = nil
			e.reader.err = fmt.Errorf("camada: %w", &domain.QuotaError{Kind: kind, Source: "kimi", Status: 401, Msg: "recusada"})
			key := e.keys.keys[testKeyID]

			_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
			gotKind, ok := domain.QuotaErrorKindOf(err)
			if !ok || gotKind != kind {
				t.Fatalf("err = %v, want kind %s", err, kind)
			}
			if e.dec.calls != 1 || e.reader.calls != 1 {
				t.Errorf("decrypt/read calls = %d/%d, want 1/1", e.dec.calls, e.reader.calls)
			}
			if m := e.metric.all(); len(m) != 1 || m[0] != [2]string{"kimi", string(kind)} {
				t.Errorf("métrica = %v, want [[kimi %s]]", m, kind)
			}
			if len(e.view.puts) != 0 {
				t.Errorf("view recebeu fotografia em erro: %+v", e.view.puts)
			}
		})
	}
}

// TestService_ReadForKey_ErroForaDoContrato: erro comum do leitor vira
// malformed_response com mensagem genérica — o texto original não se propaga
// nem vai para o log (poderia conter a chave).
func TestService_ReadForKey_ErroForaDoContrato(t *testing.T) {
	e := newTestEnv(t, Config{}, true)
	e.reader.snap = nil
	e.reader.err = errors.New("boom com " + fakeSecret)
	key := e.keys.keys[testKeyID]

	_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrMalformed {
		t.Fatalf("err = %v, want malformed_response", err)
	}
	if strings.Contains(err.Error(), fakeSecret) || strings.Contains(err.Error(), "boom") {
		t.Errorf("erro propagou o texto original: %v", err)
	}
	if strings.Contains(e.logs.String(), fakeSecret) {
		t.Fatalf("segredo apareceu no log:\n%s", e.logs.String())
	}
	if m := e.metric.all(); len(m) != 1 || m[0] != [2]string{"", "malformed_response"} {
		t.Errorf("métrica = %v, want [['' malformed_response]]", m)
	}
	if !strings.Contains(e.logs.String(), "reader violated contract") {
		t.Errorf("esperava log de violação de contrato; logs:\n%s", e.logs.String())
	}
}

// TestService_ReadForKey_SnapshotNil: leitor que devolve (nil, nil) é erro.
func TestService_ReadForKey_SnapshotNil(t *testing.T) {
	e := newTestEnv(t, Config{}, true)
	e.reader.snap = nil
	key := e.keys.keys[testKeyID]

	_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
	if kind, ok := domain.QuotaErrorKindOf(err); !ok || kind != domain.QuotaErrMalformed {
		t.Fatalf("err = %v, want malformed_response", err)
	}
	if len(e.view.puts) != 0 {
		t.Errorf("view não deveria receber nada: %+v", e.view.puts)
	}
}

// TestService_ReadForKey_FalhaLocal: erros de infra local (provedor, decrypt)
// voltam envolvidos, NÃO são QuotaError e não contam como leitura.
func TestService_ReadForKey_FalhaLocal(t *testing.T) {
	t.Run("provedor", func(t *testing.T) {
		e := newTestEnv(t, Config{}, true)
		e.provs.err = errors.New("db down")
		key := e.keys.keys[testKeyID]

		_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
		if !errors.Is(err, e.provs.err) {
			t.Fatalf("err = %v, want envolvendo o original", err)
		}
		if _, ok := domain.QuotaErrorKindOf(err); ok {
			t.Errorf("falha de DB não deveria ser QuotaError: %v", err)
		}
		if e.dec.calls != 0 || len(e.metric.all()) != 0 {
			t.Errorf("sem leitura não há decrypt nem métrica: dec=%d metric=%v", e.dec.calls, e.metric.all())
		}
	})
	t.Run("decrypt", func(t *testing.T) {
		e := newTestEnv(t, Config{}, true)
		e.dec.err = errors.New("kek antiga")
		key := e.keys.keys[testKeyID]

		_, err := e.svc.ReadForKey(context.Background(), testOrg, &key)
		if !errors.Is(err, e.dec.err) {
			t.Fatalf("err = %v, want envolvendo o original", err)
		}
		if _, ok := domain.QuotaErrorKindOf(err); ok {
			t.Errorf("falha de decrypt não deveria ser QuotaError: %v", err)
		}
		if e.reader.calls != 0 || len(e.metric.all()) != 0 {
			t.Errorf("sem decrypt não há rede nem métrica: read=%d metric=%v", e.reader.calls, e.metric.all())
		}
	})
	t.Run("chave nil", func(t *testing.T) {
		e := newTestEnv(t, Config{}, true)
		if _, err := e.svc.ReadForKey(context.Background(), testOrg, nil); err == nil {
			t.Fatal("chave nil deveria dar erro")
		}
	})
}

// TestService_ReadKeyByID valida o carregamento da chave e o erro de ausência.
func TestService_ReadKeyByID(t *testing.T) {
	e := newTestEnv(t, Config{}, true)

	snap, err := e.svc.ReadKeyByID(context.Background(), testOrg, testKeyID)
	if err != nil || snap.KeyID != testKeyID {
		t.Fatalf("ReadKeyByID = (%+v, %v)", snap, err)
	}
	if _, err := e.svc.ReadKeyByID(context.Background(), testOrg, 999); err == nil || !strings.Contains(err.Error(), "load key") {
		t.Errorf("chave inexistente: err = %v, want erro de carregamento", err)
	}
}

// TestService_GetKeyQuota_Reaproveita valida SnapshotTTL: leitura fresca é
// reaproveitada sem tocar o leitor; vencida lê de novo; force ignora a view.
func TestService_GetKeyQuota_Reaproveita(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: cfgDefaultTout, SnapshotTTL: cfgDefaultTTL}, true)
	fresh := domain.QuotaSnapshot{KeyID: testKeyID, ProviderID: testProvID, Source: "zai", ReadAt: e.now.Add(-cfgDefaultTTL + time.Minute)}
	e.view.snap = &fresh

	// Fresca: reaproveita.
	got, err := e.svc.GetKeyQuota(context.Background(), testOrg, testKeyID, false)
	if err != nil {
		t.Fatalf("GetKeyQuota fresca: %v", err)
	}
	if !got.ReadAt.Equal(fresh.ReadAt) {
		t.Errorf("esperava a leitura da view; got ReadAt %v", got.ReadAt)
	}
	if e.reader.calls != 0 || len(e.metric.all()) != 0 {
		t.Errorf("leitura fresca não deveria ler nem contar: read=%d metric=%v", e.reader.calls, e.metric.all())
	}

	// Vencida (exatamente no TTL ainda vale; um ns depois não): lê de novo.
	e.now = fresh.ReadAt.Add(cfgDefaultTTL)
	if _, err := e.svc.GetKeyQuota(context.Background(), testOrg, testKeyID, false); err != nil || e.reader.calls != 0 {
		t.Fatalf("no limite do TTL deveria reaproveitar: read=%d err=%v", e.reader.calls, err)
	}
	e.now = fresh.ReadAt.Add(cfgDefaultTTL + time.Nanosecond)
	if _, err := e.svc.GetKeyQuota(context.Background(), testOrg, testKeyID, false); err != nil || e.reader.calls != 1 {
		t.Fatalf("vencida deveria ler de novo: read=%d err=%v", e.reader.calls, err)
	}

	// force ignora a view mesmo fresca.
	e.view.snap = &domain.QuotaSnapshot{KeyID: testKeyID, ReadAt: e.now}
	before := e.reader.calls
	if _, err := e.svc.GetKeyQuota(context.Background(), testOrg, testKeyID, true); err != nil || e.reader.calls != before+1 {
		t.Fatalf("force deveria ler: read=%d err=%v", e.reader.calls, err)
	}
}

// TestService_GetKeyQuota_SemView: sem view, sempre lê.
func TestService_GetKeyQuota_SemView(t *testing.T) {
	e := newTestEnv(t, Config{}, false)
	if _, err := e.svc.GetKeyQuota(context.Background(), testOrg, testKeyID, false); err != nil || e.reader.calls != 1 {
		t.Fatalf("sem view deveria ler: read=%d err=%v", e.reader.calls, err)
	}
}

// TestService_ConfigDefaults: valores não positivos recebem os defaults
// (timeout 0 cortaria a leitura antes de começar).
func TestService_ConfigDefaults(t *testing.T) {
	e := newTestEnv(t, Config{}, false)
	if e.svc.cfg.ReadTimeout != DefaultReadTimeout || e.svc.cfg.SnapshotTTL != DefaultSnapshotTTL {
		t.Errorf("cfg = %+v, want defaults %+v", e.svc.cfg, Config{DefaultReadTimeout, DefaultSnapshotTTL})
	}
	if _, err := e.svc.ReadKeyByID(context.Background(), testOrg, testKeyID); err != nil {
		t.Fatalf("leitura com defaults: %v", err)
	}
	if !e.reader.hasDL {
		t.Error("leitura com defaults deveria ter deadline no contexto")
	}
}

// TestService_Reader expõe o leitor injetado.
func TestService_Reader(t *testing.T) {
	e := newTestEnv(t, Config{}, false)
	if e.svc.Reader() != domain.QuotaReader(e.reader) {
		t.Error("Reader() deveria devolver o leitor injetado")
	}
}

// TestService_LogSemSegredo é a prova de que NENHUM caminho do serviço põe a
// chave nos logs: captura a saída do logger durante sucesso e falhas e afirma
// que o segredo está ausente — e que key_id/host/kind estão presentes.
func TestService_LogSemSegredo(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: cfgDefaultTout, SnapshotTTL: cfgDefaultTTL}, true)
	e.svc.logger = slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	key := e.keys.keys[testKeyID]

	// Sucesso.
	if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err != nil {
		t.Fatalf("sucesso: %v", err)
	}
	// Falha classificada — a mensagem do provedor simulada traz o segredo:
	// não pode vazar, porque o serviço não loga Msg.
	e.reader.snap = nil
	e.reader.err = &domain.QuotaError{Kind: domain.QuotaErrAuthFailed, Source: "zai", Status: 401, Msg: "Bearer " + fakeSecret}
	if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err == nil {
		t.Fatal("falha: esperava erro")
	}
	// Falha fora do contrato, com o segredo no texto do erro.
	e.reader.err = errors.New("panic: " + fakeSecret)
	if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err == nil {
		t.Fatal("falha fora do contrato: esperava erro")
	}
	// Não suportado.
	e.reader.supports = false
	if _, err := e.svc.ReadForKey(context.Background(), testOrg, &key); err == nil {
		t.Fatal("não suportado: esperava erro")
	}

	logs := e.logs.String()
	if strings.Contains(logs, fakeSecret) {
		t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", logs)
	}
	for _, want := range []string{`"key_id":7`, `"host":"` + testHost + `"`, `"kind":"auth_failed"`, "quota read ok"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log deveria conter %s; logs:\n%s", want, logs)
		}
	}
}
