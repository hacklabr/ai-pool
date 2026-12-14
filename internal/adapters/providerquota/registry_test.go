package providerquota

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do Registry de leitura de cota (RF-14) com httptest.Server.
// =============================================================================

const testKey = "sk-REGISTRY-SECRET-123"

// recordedRequest captura o que o servidor de teste recebeu.
type recordedRequest struct {
	method string
	path   string
	auth   string
	accept string
	hits   atomic.Int32
}

// echoRead é um interpretador mínimo: devolve o corpo como rótulo do plano e
// marca a origem, para provar que o Registry devolve a fotografia como veio.
var echoRead ReadFunc = func(status int, body []byte) (*domain.QuotaSnapshot, error) {
	if status != http.StatusOK {
		err := statusError(status, body)
		err.Source = "fake"
		return nil, err
	}
	return &domain.QuotaSnapshot{Source: "fake", PlanLabel: string(body)}, nil
}

// newRecordedServer sobe um servidor de teste que grava método, caminho e
// headers de cada pedido recebido.
func newRecordedServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *recordedRequest) {
	t.Helper()
	rec := &recordedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.hits.Add(1)
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.auth = r.Header.Get("Authorization")
		rec.accept = r.Header.Get("Accept")
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// newTestRegistry sobe um servidor que responde com status/body (ou handler)
// e registra o host dele na tabela apontando para path.
func newTestRegistry(t *testing.T, path string, h http.HandlerFunc, opts ...Option) (*Registry, *httptest.Server, *recordedRequest) {
	t.Helper()
	srv, rec := newRecordedServer(t, h)

	opts = append([]Option{WithHost(hostKey(srv.URL), srv.URL+path, echoRead)}, opts...)
	return NewRegistry(nil, opts...), srv, rec
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// TestRegistry_Supports valida o casamento por host do endereço-base.
func TestRegistry_Supports(t *testing.T) {
	r := NewRegistry(nil, WithHost("API.Exemplo.com", "https://api.exemplo.com/usage", echoRead))
	cases := []struct {
		name    string
		baseURL string
		want    bool
	}{
		{"host exato", "https://api.exemplo.com", true},
		{"com caminho", "https://api.exemplo.com/v4", true},
		{"com porta (o host decide)", "https://api.exemplo.com:8443/v4", true},
		{"maiúsculas no host", "https://API.EXEMPLO.COM/v4", true},
		{"outro host", "https://api.outro.com/v4", false},
		{"subdomínio não casa", "https://x.api.exemplo.com", false},
		{"sem esquema (sem host)", "api.exemplo.com/v4", false},
		{"vazio", "", false},
		{"lixo", "://", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := r.Supports(c.baseURL); got != c.want {
				t.Errorf("Supports(%q) = %v, want %v", c.baseURL, got, c.want)
			}
		})
	}
}

// TestRegistry_WithHost_ignoraVazios: host/URL/leitor vazios não registram.
func TestRegistry_WithHost_ignoraVazios(t *testing.T) {
	r := NewRegistry(nil,
		WithHost("", "https://a.com/u", echoRead),
		WithHost("a.com", "", echoRead),
		WithHost("b.com", "https://b.com/u", nil),
	)
	if r.Supports("https://a.com") || r.Supports("https://b.com") {
		t.Error("linha vazia não deveria ser registrada")
	}
}

// TestRegistry_TabelaDefault: todo Registry nasce com as duas linhas da
// tabela default (api.z.ai → zai, api.kimi.com → kimi), com as URLs fixas e os
// leitores reais; qualquer outro host — inclusive vizinhos parecidos — fica
// fora.
func TestRegistry_TabelaDefault(t *testing.T) {
	r := NewRegistry(nil)
	if len(r.hosts) != 2 {
		t.Fatalf("tabela default tem %d linhas, want 2: %v", len(r.hosts), r.hosts)
	}
	cases := []struct {
		name    string
		baseURL string
		want    bool
	}{
		{"z.ai com o caminho do proxy", "https://api.z.ai/api/paas/v4", true},
		{"z.ai só o host", "https://api.z.ai", true},
		{"z.ai em maiúsculas", "https://API.Z.AI/api/paas/v4", true},
		{"z.ai com porta", "https://api.z.ai:443/api/paas/v4", true},
		{"kimi com o caminho do proxy", "https://api.kimi.com/coding/v1", true},
		{"kimi em maiúsculas com porta", "https://API.KIMI.COM:443/coding/v1", true},
		{"kimi com espaços", "  https://api.kimi.com/coding/v1  ", true},
		{"openai", "https://api.openai.com/v1", false},
		{"kimi global (fora do escopo)", "https://api.kimi.ai/coding/v1", false},
		{"zhipu (fora do escopo)", "https://open.bigmodel.cn/api/paas/v4", false},
		{"subdomínio", "https://x.api.z.ai/v1", false},
		{"sufixo malicioso", "https://api.z.ai.evil.example/v1", false},
		{"host da z.ai como usuário da URL", "https://api.z.ai@api.evil.example/v1", false},
		{"vazio", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := r.Supports(c.baseURL); got != c.want {
				t.Errorf("Supports(%q) = %v, want %v", c.baseURL, got, c.want)
			}
		})
	}

	if got := r.hosts[zaiHost].usageURL; got != "https://api.z.ai/api/monitor/usage/quota/limit" {
		t.Errorf("URL da z.ai = %q", got)
	}
	if got := r.hosts[kimiHost].usageURL; got != "https://api.kimi.com/coding/v1/usages" {
		t.Errorf("URL da kimi = %q", got)
	}
	// Os leitores da tabela são os reais: cada um marca a própria origem.
	snap, err := r.hosts[zaiHost].read(200, []byte(oneWindow))
	if err != nil || snap.Source != "zai" {
		t.Errorf("leitor da z.ai = (%+v, %v), want Source zai", snap, err)
	}
	snap, err = r.hosts[kimiHost].read(200, []byte(`{"usage":{"limit":"1","used":"0"}}`))
	if err != nil || snap.Source != "kimi" {
		t.Errorf("leitor da kimi = (%+v, %v), want Source kimi", snap, err)
	}
}

// TestRegistry_WithHost_SubstituiDefault: WithHost depois da tabela default
// troca a linha do host (é assim que os testes apontam o host real para um
// httptest.Server) e deixa a outra linha default intacta.
func TestRegistry_WithHost_SubstituiDefault(t *testing.T) {
	srv, _ := newRecordedServer(t, respond(200, oneWindow))
	r := NewRegistry(nil, WithHost("API.Z.AI:443", srv.URL+"/x", parseZai))

	if got := r.hosts[zaiHost].usageURL; got != srv.URL+"/x" {
		t.Errorf("URL da z.ai = %q, want a do servidor de teste", got)
	}
	if got := r.hosts[kimiHost].usageURL; got != kimiUsageURL {
		t.Errorf("linha default da kimi foi alterada: %q", got)
	}
	if len(r.hosts) != 2 {
		t.Errorf("tabela = %d linhas, want 2", len(r.hosts))
	}
}

// TestRegistry_ReadQuota_LeitoresDaTabelaDefault: caminho completo do
// Registry com os leitores reais. O endereço-base é o de produção (o host casa
// pela tabela default) e só a URL da linha é trocada pela do httptest.Server —
// a leitura nunca sai para a internet.
func TestRegistry_ReadQuota_LeitoresDaTabelaDefault(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name    string
		host    string
		path    string
		baseURL string
		body    string
		source  string
		plan    string
		windows []wantWindow
	}{
		{"zai", "api.z.ai", "/api/monitor/usage/quota/limit", "https://api.z.ai/api/paas/v4", zaiCreditsFixture, "zai", "pro", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(1), reset: ts(time.UnixMilli(1787257978907).UTC()), unit: "credits", used: f(65), total: f(12000), remaining: f(11934)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(1), reset: ts(time.UnixMilli(1787844668997).UTC()), unit: "credits", used: f(65), total: f(60000), remaining: f(59934)},
		}},
		{"zai em maiúsculas com porta", "api.z.ai", "/api/monitor/usage/quota/limit", "https://API.Z.AI:443/api/paas/v4", zaiCreditsFixture, "zai", "pro", nil},
		{"kimi", "api.kimi.com", "/coding/v1/usages", "https://api.kimi.com/coding/v1", kimiMigratedFixture, "kimi", "", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(49.5422), reset: ts(time.Date(2026, 10, 8, 11, 50, 22, 0, time.UTC))},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(26.36), reset: ts(time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC))},
		}},
		{"kimi com porta", "api.kimi.com", "/coding/v1/usages", "https://api.kimi.com:443/coding/v1", kimiMigratedFixture, "kimi", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, rec := newRecordedServer(t, respond(200, c.body))
			// Linha default (leitor real) apontando para o servidor de teste.
			r := NewRegistry(nil)
			entry := r.hosts[normalizeHost(c.host)]
			entry.usageURL = srv.URL + c.path
			r.hosts[normalizeHost(c.host)] = entry

			if !r.Supports(c.baseURL) {
				t.Fatalf("Supports(%q) = false; o host deveria casar pela tabela default", c.baseURL)
			}
			snap, err := r.ReadQuota(context.Background(), c.baseURL, testKey)
			if err != nil {
				t.Fatalf("ReadQuota: %v", err)
			}
			if snap.Source != c.source || snap.PlanLabel != c.plan {
				t.Errorf("Source/PlanLabel = %q/%q, want %s/%q", snap.Source, snap.PlanLabel, c.source, c.plan)
			}
			if snap.KeyID != 0 || snap.ProviderID != 0 || !snap.ReadAt.IsZero() {
				t.Errorf("Registry não deveria carimbar KeyID/ProviderID/ReadAt: %+v", snap)
			}
			if c.windows != nil {
				assertWindows(t, snap.Windows, c.windows)
			}
			if rec.hits.Load() != 1 || rec.method != http.MethodGet || rec.path != c.path {
				t.Errorf("pedido inesperado: hits=%d method=%s path=%s", rec.hits.Load(), rec.method, rec.path)
			}
			if rec.auth != "Bearer "+testKey || rec.accept != "application/json" {
				t.Errorf("headers inesperados: Authorization=%q Accept=%q", rec.auth, rec.accept)
			}
		})
	}
}

// TestRegistry_ReadQuota_RespostasReais: o caminho completo do Registry com
// as quatro formas reais vistas no ambiente de integração (2026-12-14) — as
// duas que deram certo e as duas que falharam — pelos leitores da tabela
// default, com a URL trocada pela do httptest.Server.
func TestRegistry_ReadQuota_RespostasReais(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name    string
		host    string
		body    string
		kind    domain.QuotaErrorKind // "" = sucesso
		msg     string
		windows []wantWindow
	}{
		{"zai: plano max", zaiHost, zaiRealWorkingFixture, "", "", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(38), reset: ts(time.UnixMilli(1797260724485).UTC()), unit: "credits", used: f(9500), total: f(25000), remaining: f(15500)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(7), reset: ts(time.UnixMilli(1797827738997).UTC()), unit: "credits", used: f(9100), total: f(130000), remaining: f(120900)},
		}},
		{"zai: sem plano de código", zaiHost, zaiRealNoPlanFixture, domain.QuotaErrProvider, "conta sem plano de código no provedor", nil},
		{"kimi: plano híbrido 5h + 7d", kimiHost, kimiRealHybridFixture, "", "", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(5.61), reset: ts(time.Date(2026, 12, 14, 12, 34, 56, 0, time.UTC))},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(9.52), reset: ts(time.Date(2026, 12, 21, 12, 34, 56, 0, time.UTC))},
		}},
		{"kimi: chave sem plano (payload vazio)", kimiHost, `{}`, domain.QuotaErrProvider, "resposta vazia do provedor (conta sem plano de código?)", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := newRecordedServer(t, respond(200, c.body))
			r := NewRegistry(nil)
			entry := r.hosts[c.host]
			entry.usageURL = srv.URL + "/x"
			r.hosts[c.host] = entry

			snap, err := r.ReadQuota(context.Background(), "https://"+c.host+"/v1", testKey)
			if c.kind == "" {
				if err != nil {
					t.Fatalf("ReadQuota: %v", err)
				}
				if snap.Source == "" || snap.KeyID != 0 || !snap.ReadAt.IsZero() {
					t.Errorf("fotografia inesperada: %+v", snap)
				}
				assertWindows(t, snap.Windows, c.windows)
				return
			}
			var qe *domain.QuotaError
			if snap != nil || !errors.As(err, &qe) {
				t.Fatalf("esperava *QuotaError, got (%+v, %v)", snap, err)
			}
			if qe.Kind != c.kind || qe.Msg != c.msg || qe.Status != 200 || qe.Source == "" {
				t.Errorf("erro = {%s %q %d %q}, want {%s <origem> 200 %q}", qe.Kind, qe.Source, qe.Status, qe.Msg, c.kind, c.msg)
			}
		})
	}
}

// TestRegistry_LogSemSegredo_CaminhosDeErro: nos caminhos de erro dos
// leitores reais (status de erro, envelope success:false, corpo
// irreconhecível) a chave não aparece nos logs — mesmo quando o provedor a
// ecoa no corpo de erro. O logger é o cru de teste (sem SanitizingHandler):
// a prova é de que o próprio pacote não emite o segredo. A chave ecoada
// também some da mensagem do erro (QuotaError.Msg), inclusive quando o
// truncamento da sanitização cortaria a chave no meio.
func TestRegistry_LogSemSegredo_CaminhosDeErro(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		path     string
		h        http.HandlerFunc
		kind     domain.QuotaErrorKind
		status   int
		redacted bool // o corpo ecoa a chave na mensagem: deve vir [redacted]
	}{
		{"zai 401 com a chave no corpo", zaiHost, "/api/monitor/usage/quota/limit",
			respond(401, `{"error":"invalid key `+testKey+`"}`), domain.QuotaErrAuthFailed, 401, true},
		{"zai envelope de credencial com a chave na msg", zaiHost, "/api/monitor/usage/quota/limit",
			respond(200, `{"code":1001,"msg":"token `+testKey+` expired","success":false}`), domain.QuotaErrAuthFailed, 200, true},
		{"zai corpo irreconhecível", zaiHost, "/api/monitor/usage/quota/limit",
			respond(200, `<html>`+testKey+`</html>`), domain.QuotaErrMalformed, 200, false},
		{"kimi 401 (sonda)", kimiHost, "/coding/v1/usages",
			respond(401, kimiProbeAuthFixture), domain.QuotaErrAuthFailed, 401, false},
		{"kimi 500 com a chave no corpo", kimiHost, "/coding/v1/usages",
			respond(500, `{"error":"`+testKey+`"}`), domain.QuotaErrProvider, 500, true},
		{"kimi corpo irreconhecível", kimiHost, "/coding/v1/usages",
			respond(200, `{"usages":{"limit_5h":"`+testKey+`"}}`), domain.QuotaErrMalformed, 200, false},
		{"kimi 500 com a chave cortada pelo truncamento da sanitização", kimiHost, "/coding/v1/usages",
			// 190 caracteres antes da chave: sem a redação antes do truncamento
			// (200 de saída), sobraria "sk-REGISTR" na mensagem.
			respond(500, strings.Repeat("x", 190)+testKey+strings.Repeat("y", 50)), domain.QuotaErrProvider, 500, true},
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := newRecordedServer(t, c.h)
			r := NewRegistry(nil, WithLogger(logger))
			entry := r.hosts[normalizeHost(c.host)]
			entry.usageURL = srv.URL + c.path
			r.hosts[normalizeHost(c.host)] = entry

			snap, err := r.ReadQuota(context.Background(), "https://"+c.host+"/v1", testKey)
			var qe *domain.QuotaError
			if snap != nil || !errors.As(err, &qe) {
				t.Fatalf("esperava *QuotaError, got (%+v, %v)", snap, err)
			}
			if qe.Kind != c.kind || qe.Source == "" || qe.Status != c.status {
				t.Errorf("erro = {%s %q %d}, want {%s <origem> %d}", qe.Kind, qe.Source, qe.Status, c.kind, c.status)
			}
			if strings.Contains(err.Error(), testKey[:8]) {
				t.Errorf("SEGREDO (ou pedaço) NO ERRO: %v", err)
			}
			if got := strings.Contains(qe.Msg, "[redacted]"); got != c.redacted {
				t.Errorf("Msg = %q, [redacted] presente = %v, want %v", qe.Msg, got, c.redacted)
			}
		})
	}

	out := logs.String()
	if strings.Contains(out, testKey) {
		t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", out)
	}
	for _, want := range []string{`"host":"api.z.ai"`, `"host":"api.kimi.com"`, `"status":401`, `"status":500`, `"status":200`, "quota usage response"} {
		if !strings.Contains(out, want) {
			t.Errorf("log deveria conter %s; logs:\n%s", want, out)
		}
	}
}

// TestRegistry_ReadQuota_Requisicao valida o pedido (GET, Bearer, Accept), o
// repasse de status/corpo ao interpretador e que KeyID/ProviderID/ReadAt
// ficam para o caller carimbar.
func TestRegistry_ReadQuota_Requisicao(t *testing.T) {
	r, srv, rec := newTestRegistry(t, "/usages", respond(200, `{"limits":[]}`))

	snap, err := r.ReadQuota(context.Background(), srv.URL+"/v1", testKey)
	if err != nil {
		t.Fatalf("ReadQuota: %v", err)
	}
	if snap.Source != "fake" || snap.PlanLabel != `{"limits":[]}` {
		t.Errorf("fotografia inesperada: %+v", snap)
	}
	if snap.KeyID != 0 || snap.ProviderID != 0 || !snap.ReadAt.IsZero() {
		t.Errorf("Registry não deveria carimbar KeyID/ProviderID/ReadAt: %+v", snap)
	}

	if rec.hits.Load() != 1 || rec.method != http.MethodGet || rec.path != "/usages" {
		t.Errorf("pedido inesperado: hits=%d method=%s path=%s", rec.hits.Load(), rec.method, rec.path)
	}
	if rec.auth != "Bearer "+testKey {
		t.Errorf("Authorization = %q, want Bearer <chave>", rec.auth)
	}
	if rec.accept != "application/json" {
		t.Errorf("Accept = %q, want application/json", rec.accept)
	}
}

// TestRegistry_ReadQuota_HostDesconhecido: sem linha na tabela não há rede.
func TestRegistry_ReadQuota_HostDesconhecido(t *testing.T) {
	r, _, rec := newTestRegistry(t, "/usages", respond(200, "{}"))

	_, err := r.ReadQuota(context.Background(), "https://nao-registrado.example/v1", testKey)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrNotSupported {
		t.Fatalf("err = %v, want not_supported", err)
	}
	if rec.hits.Load() != 0 {
		t.Errorf("rede foi tocada para host desconhecido: %d hits", rec.hits.Load())
	}
}

// TestRegistry_ReadQuota_StatusErro valida o fluxo de status ≠ 200: o
// interpretador recebe status e corpo e classifica (401/403 → auth_failed).
func TestRegistry_ReadQuota_StatusErro(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   domain.QuotaErrorKind
	}{
		{401, domain.QuotaErrAuthFailed},
		{403, domain.QuotaErrAuthFailed},
		{429, domain.QuotaErrProvider},
		{500, domain.QuotaErrProvider},
		{302, domain.QuotaErrProvider},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			r, srv, _ := newTestRegistry(t, "/usages", respond(tc.status, `{"error":"nope"}`))
			_, err := r.ReadQuota(context.Background(), srv.URL, testKey)

			kind, ok := domain.QuotaErrorKindOf(err)
			if !ok || kind != tc.want {
				t.Fatalf("status %d: err = %v, want %s", tc.status, err, tc.want)
			}
			var qe *domain.QuotaError
			errors.As(err, &qe)
			if qe.Status != tc.status {
				t.Errorf("Status = %d, want %d", qe.Status, tc.status)
			}
			if qe.Source != "fake" || qe.Msg != `{"error":"nope"}` {
				t.Errorf("Source/Msg = %q/%q; o Registry não deve reescrever o erro do leitor", qe.Source, qe.Msg)
			}
		})
	}
}

// TestRegistry_ReadQuota_StatusErroSemErroDoLeitor: interpretador que devolve
// fotografia para um status ≠ 200 é ignorado — falha HTTP nunca vira número.
func TestRegistry_ReadQuota_StatusErroSemErroDoLeitor(t *testing.T) {
	srv := httptest.NewServer(respond(503, `{"level":"pro"}`))
	defer srv.Close()
	r := NewRegistry(nil, WithHost(hostKey(srv.URL), srv.URL, func(int, []byte) (*domain.QuotaSnapshot, error) {
		return &domain.QuotaSnapshot{Source: "fake", PlanLabel: "pro"}, nil
	}))

	snap, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	if snap != nil {
		t.Fatalf("status 503 virou fotografia: %+v", snap)
	}
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrProvider {
		t.Fatalf("err = %v, want provider_error", err)
	}
	var qe *domain.QuotaError
	errors.As(err, &qe)
	if qe.Status != 503 || qe.Msg != `{"level":"pro"}` {
		t.Errorf("erro defensivo = %+v; want Status 503 e msg sanitizada do corpo", qe)
	}
}

// TestRegistry_ReadQuota_Rede: servidor fechado → network_error.
func TestRegistry_ReadQuota_Rede(t *testing.T) {
	srv := httptest.NewServer(respond(200, "{}"))
	url := srv.URL
	srv.Close()
	r := NewRegistry(nil, WithHost(hostKey(url), url, echoRead))

	_, err := r.ReadQuota(context.Background(), url, testKey)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrNetwork {
		t.Fatalf("err = %v, want network_error", err)
	}
	// O erro de transporte não é propagado (pode trazer a URL).
	var qe *domain.QuotaError
	errors.As(err, &qe)
	if strings.Contains(err.Error(), url) {
		t.Errorf("erro de rede expôs a URL: %v", err)
	}
	if qe.Status != 0 {
		t.Errorf("Status = %d, want 0 (sem resposta)", qe.Status)
	}
}

// TestRegistry_ReadQuota_Timeout: provedor lento → network_error pelo
// timeout do contexto (WithTimeout).
func TestRegistry_ReadQuota_Timeout(t *testing.T) {
	release := make(chan struct{})
	r, srv, _ := newTestRegistry(t, "/usages", func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-release:
		case <-req.Context().Done():
		}
		_, _ = io.WriteString(w, "{}")
	}, WithTimeout(50*time.Millisecond))
	defer close(release)

	start := time.Now()
	_, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("leitura levou %v; o timeout não foi aplicado", took)
	}
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrNetwork {
		t.Fatalf("err = %v, want network_error (timeout)", err)
	}
}

// TestRegistry_ReadQuota_TimeoutRespeitaCaller: um deadline do caller mais
// curto que o timeout do Registry prevalece.
func TestRegistry_ReadQuota_TimeoutRespeitaCaller(t *testing.T) {
	release := make(chan struct{})
	r, srv, _ := newTestRegistry(t, "/usages", func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}, WithTimeout(5*time.Second))
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.ReadQuota(ctx, srv.URL, testKey)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("leitura levou %v; o deadline do caller não prevaleceu", took)
	}
	if kind, ok := domain.QuotaErrorKindOf(err); !ok || kind != domain.QuotaErrNetwork {
		t.Fatalf("err = %v, want network_error", err)
	}
}

// TestRegistry_ReadQuota_CorpoGrande: 200 acima de MaxBody → malformed, sem
// chamar o interpretador.
func TestRegistry_ReadQuota_CorpoGrande(t *testing.T) {
	var readCalls atomic.Int32
	srv := httptest.NewServer(respond(200, strings.Repeat("x", 1024)))
	defer srv.Close()
	r := NewRegistry(nil,
		WithHost(hostKey(srv.URL), srv.URL, func(status int, body []byte) (*domain.QuotaSnapshot, error) {
			readCalls.Add(1)
			return echoRead(status, body)
		}),
		WithMaxBody(256),
	)

	_, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrMalformed {
		t.Fatalf("err = %v, want malformed_response", err)
	}
	if readCalls.Load() != 0 {
		t.Errorf("interpretador chamado com corpo acima do limite: %d", readCalls.Load())
	}
}

// TestRegistry_ReadQuota_CorpoGrandeEmErro: em status ≠ 200 o corpo é
// truncado para a mensagem e o interpretador ainda classifica o erro.
func TestRegistry_ReadQuota_CorpoGrandeEmErro(t *testing.T) {
	var gotLen atomic.Int64
	r, srv, _ := newTestRegistry(t, "/usages", respond(500, strings.Repeat("y", 64*1024)), WithMaxBody(64))
	// Substitui o interpretador para medir o corpo recebido.
	r.hosts[hostKey(srv.URL)] = hostEntry{usageURL: srv.URL, read: func(status int, body []byte) (*domain.QuotaSnapshot, error) {
		gotLen.Store(int64(len(body)))
		return echoRead(status, body)
	}}

	_, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	if kind, ok := domain.QuotaErrorKindOf(err); !ok || kind != domain.QuotaErrProvider {
		t.Fatalf("err = %v, want provider_error", err)
	}
	if n := gotLen.Load(); n != int64(errorBodyMax) {
		t.Errorf("corpo passado ao interpretador = %d bytes, want %d", n, errorBodyMax)
	}
}

// TestRegistry_ReadQuota_ErroForaDoContrato: erro comum do interpretador vira
// malformed com mensagem genérica (o texto original pode trazer a chave).
func TestRegistry_ReadQuota_ErroForaDoContrato(t *testing.T) {
	srv := httptest.NewServer(respond(200, "{}"))
	defer srv.Close()
	r := NewRegistry(nil, WithHost(hostKey(srv.URL), srv.URL, func(int, []byte) (*domain.QuotaSnapshot, error) {
		return nil, errors.New("boom " + testKey)
	}))

	_, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok || kind != domain.QuotaErrMalformed {
		t.Fatalf("err = %v, want malformed_response", err)
	}
	if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "boom") {
		t.Errorf("texto original propagado: %v", err)
	}
}

// TestRegistry_ReadQuota_SnapshotNil: (nil, nil) é erro.
func TestRegistry_ReadQuota_SnapshotNil(t *testing.T) {
	srv := httptest.NewServer(respond(200, "{}"))
	defer srv.Close()
	r := NewRegistry(nil, WithHost(hostKey(srv.URL), srv.URL, func(int, []byte) (*domain.QuotaSnapshot, error) {
		return nil, nil
	}))

	snap, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	if snap != nil || err == nil {
		t.Fatalf("esperava erro para (nil, nil); got (%+v, %v)", snap, err)
	}
	if kind, ok := domain.QuotaErrorKindOf(err); !ok || kind != domain.QuotaErrMalformed {
		t.Fatalf("err = %v, want malformed_response", err)
	}
}

// TestRegistry_ReadQuota_StatusPreenchido: erro do interpretador sem Status
// recebe o status HTTP da resposta.
func TestRegistry_ReadQuota_StatusPreenchido(t *testing.T) {
	srv := httptest.NewServer(respond(418, "teapot"))
	defer srv.Close()
	r := NewRegistry(nil, WithHost(hostKey(srv.URL), srv.URL, func(int, []byte) (*domain.QuotaSnapshot, error) {
		return nil, &domain.QuotaError{Kind: domain.QuotaErrProvider, Source: "fake", Msg: "sem status"}
	}))

	_, err := r.ReadQuota(context.Background(), srv.URL, testKey)
	var qe *domain.QuotaError
	if !errors.As(err, &qe) || qe.Status != 418 {
		t.Fatalf("Status = %+v, want 418", qe)
	}
}

// TestRegistry_LogSemSegredo prova que a chave nunca aparece nos logs do
// Registry (sucesso e falha de rede).
func TestRegistry_LogSemSegredo(t *testing.T) {
	var logs bytes.Buffer
	r, srv, _ := newTestRegistry(t, "/usages", respond(200, `{"ok":true}`), WithLogger(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))

	if _, err := r.ReadQuota(context.Background(), srv.URL, testKey); err != nil {
		t.Fatalf("ReadQuota: %v", err)
	}
	srv.Close()
	if _, err := r.ReadQuota(context.Background(), srv.URL, testKey); err == nil {
		t.Fatal("esperava erro de rede após fechar o servidor")
	}

	out := logs.String()
	if strings.Contains(out, testKey) {
		t.Fatalf("SEGREDO VAZOU NO LOG:\n%s", out)
	}
	for _, want := range []string{"quota usage response", "quota usage request failed", `"status":200`} {
		if !strings.Contains(out, want) {
			t.Errorf("log deveria conter %s; logs:\n%s", want, out)
		}
	}
}

// TestStatusError valida a classificação de status e a sanitização da msg.
func TestStatusError(t *testing.T) {
	cases := map[int]domain.QuotaErrorKind{
		401: domain.QuotaErrAuthFailed,
		403: domain.QuotaErrAuthFailed,
		400: domain.QuotaErrProvider,
		404: domain.QuotaErrProvider,
		429: domain.QuotaErrProvider,
		500: domain.QuotaErrProvider,
	}
	for status, want := range cases {
		err := statusError(status, []byte("  linha 1\n\tlinha 2  "))
		if err.Kind != want || err.Status != status {
			t.Errorf("statusError(%d) = {%s, %d}, want {%s, %d}", status, err.Kind, err.Status, want, status)
		}
		if err.Msg != "linha 1 linha 2" {
			t.Errorf("statusError(%d).Msg = %q, want sanitizada em uma linha", status, err.Msg)
		}
		if err.Source != "" {
			t.Errorf("statusError não deveria preencher Source (papel do interpretador): %q", err.Source)
		}
	}
	if err := statusError(500, nil); err.Msg != "" {
		t.Errorf("corpo vazio deveria gerar Msg vazia: %q", err.Msg)
	}
	if got := statusError(500, []byte(strings.Repeat("z", 1000))).Msg; len(got) > 210 {
		t.Errorf("Msg longa não foi truncada: %d chars", len(got))
	}
}

// TestHostKey valida a extração e canonicalização do host.
func TestHostKey(t *testing.T) {
	cases := map[string]string{
		"https://api.z.ai/api/coding/paas/v4": "api.z.ai",
		"https://API.KIMI.COM:443/coding/v1":  "api.kimi.com",
		"http://127.0.0.1:8080":               "127.0.0.1",
		"http://[::1]:8080/x":                 "::1",
		"  https://a.com  ":                   "a.com",
		"a.com":                               "",
		"":                                    "",
		"not a url":                           "",
	}
	for in, want := range cases {
		if got := hostKey(in); got != want {
			t.Errorf("hostKey(%q) = %q, want %q", in, got, want)
		}
	}
	if got := normalizeHost("Example.COM:8443"); got != "example.com" {
		t.Errorf("normalizeHost(Example.COM:8443) = %q, want example.com", got)
	}
}
