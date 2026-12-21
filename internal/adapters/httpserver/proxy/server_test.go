package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/config"
	"github.com/hacklabr/ai-pool/internal/domain"
	"log/slog"
)

// =============================================================================
// Testes de integração do Proxy Core com mock upstream.
//
// Estes testes exercitam o fluxo completo:
//   - AuthMiddleware (stub que aceita tudo ou nega tudo, conforme configurado).
//   - parseRequestSpec.
//   - KeyResolver (stub retornando provedor mock + URL do upstream de teste).
//   - buildUpstreamRequest + sendUpstream.
//   - handleUpstreamResponse (copy OU streamSSE).
//
// Não usamos DB real. Os stubs são definidos abaixo.
// =============================================================================

// --- Stubs de dependências ---

// acceptAllTokenValidator aceita QUALQUER token; popula user admin.
// Útil para testes que querem focar no fluxo de proxy, não em auth.
type acceptAllTokenValidator struct {
	user *domain.User
}

func (a acceptAllTokenValidator) Validate(_ context.Context, _ string) (*domain.User, *domain.APIToken, error) {
	if a.user == nil {
		a.user = &domain.User{ID: 1, OrgID: domain.DefaultOrganizationID, Username: "tester", Role: domain.RoleUser, Status: domain.UserStatusActive}
	}
	tok := &domain.APIToken{ID: 10, UserID: a.user.ID, OrgID: a.user.OrgID, KeyID: "TESTTEST", Status: domain.APITokenStatusActive}
	return a.user, tok, nil
}

// staticKeyResolver sempre retorna o mesmo provider+key+url (para testes).
type staticKeyResolver struct {
	provider domain.Provider
	key      domain.ProviderKey
	value    []byte
}

func (s staticKeyResolver) ResolveKey(_ context.Context, _ domain.OrganizationID, _ string) (*domain.KeyResolution, error) {
	return &domain.KeyResolution{
		Provider:       s.provider,
		Key:            s.key,
		DecryptedValue: s.value,
	}, nil
}

// --- Helpers ---

func newTestServer(t *testing.T, upstreamURL string) (*Server, *config.Config) {
	t.Helper()
	cfg := &config.Config{
		DevMode:                       true,
		UpstreamOverallTimeout:        5 * time.Second,
		UpstreamFirstByteTimeout:      2 * time.Second,
		UpstreamIdleChunkTimeout:      2 * time.Second,
		UpstreamResponseHeaderTimeout: 2 * time.Second,
		RequestBodyMaxBytes:           1024 * 1024,
	}
	provider := domain.Provider{
		ID:       1,
		OrgID:    domain.DefaultOrganizationID,
		Name:     "TestProvider",
		Slug:     "test",
		BaseURL:  upstreamURL, // já termina sem /
		APISpec:  "openai",
		IsActive: true,
	}
	key := domain.ProviderKey{
		ID:         100,
		ProviderID: 1,
		OrgID:      domain.DefaultOrganizationID,
		Label:      "test-key",
		Status:     domain.KeyStatusEnabled,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(
		cfg, logger,
		acceptAllTokenValidator{},
		staticKeyResolver{provider: provider, key: key, value: []byte("test-secret-key")},
		http.DefaultClient, // para httptest.NewServer (que usa http.DefaultTransport)
	)
	return srv, cfg
}

func serveStreamingRequest(srv *Server) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

type controlledStreamBody struct {
	first   []byte
	unblock <-chan struct{}
	err     error
	sent    bool
}

func (b *controlledStreamBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, b.first), nil
	}
	<-b.unblock
	return 0, b.err
}

func (b *controlledStreamBody) Close() error { return nil }

type writeNotifyingRecorder struct {
	*httptest.ResponseRecorder
	wrote chan struct{}
}

func (r *writeNotifyingRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(p)
	select {
	case r.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func assertTerminalStreamError(t *testing.T, body, code string) {
	t.Helper()
	if !strings.Contains(body, `data: {"error":`) {
		t.Errorf("body não contém envelope de erro SSE: %q", body)
	}
	if !strings.Contains(body, `"code":"`+code+`"`) {
		t.Errorf("body não contém code %q: %q", code, body)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("body não termina com DONE: %q", body)
	}
	if strings.Count(body, "data: [DONE]") != 1 {
		t.Errorf("body contém DONE duplicado: %q", body)
	}
	if strings.Contains(body, `"finish_reason":"stop"`) {
		t.Errorf("erro do proxy fabricou finish_reason=stop: %q", body)
	}
}

// --- Testes ---

// TestProxy_NonStreamingChat happy path: cliente manda chat sem stream,
// provedor mock responde com JSON, proxy repassa.
func TestProxy_NonStreamingChat(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Valida que recebeu Authorization substituída.
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer test-secret-key") {
			t.Errorf("upstream got wrong auth: %q", auth)
		}
		// Valida User-Agent default (sem override configurado).
		ua := r.Header.Get("User-Agent")
		if ua == "" {
			// Go coloca um default; tudo bem se não setamos override.
		}
		// Valida path: o prefixo /v1 do proxy é DESCARTADO (a versão vive no
		// base_url do provedor); o endpoint /chat/completions é anexado a ele.
		if r.URL.Path != "/chat/completions" {
			t.Errorf("upstream path = %q, want /chat/completions", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-x","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"hi"`) {
		t.Errorf("body não contém resposta esperada: %s", body)
	}
}

// TestProxy_StreamingChat happy path: streaming SSE com flush imediato.
//
// O mock upstream envia 3 chunks SSE; o proxy deve repassar todos.
func TestProxy_StreamingChat(t *testing.T) {
	chunks := []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n",
		"data: [DONE]\n\n",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("upstream sem Flusher")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"hel", "lo", "[DONE]"} {
		if !strings.Contains(body, want) {
			t.Errorf("body não contém %q: %s", want, body)
		}
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q", ct)
	}
}

// TestProxy_StreamingWithoutOverallTimeout atravessa um teto curto que antes
// cortaria o stream. Com overall=0, os chunks e o DONE originais seguem intactos.
func TestProxy_StreamingWithoutOverallTimeout(t *testing.T) {
	const formerCap = 40 * time.Millisecond
	chunks := []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"resposta \"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"longa\"}}]}\n\n",
		"data: [DONE]\n\n",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for i, chunk := range chunks {
			if i == 1 {
				time.Sleep(3 * formerCap)
			}
			_, _ = w.Write([]byte(chunk))
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	srv, cfg := newTestServer(t, upstream.URL)
	cfg.UpstreamOverallTimeout = 0
	srv.streamCfg.Overall = 0
	rec := serveStreamingRequest(srv)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if got, want := rec.Body.String(), strings.Join(chunks, ""); got != want {
		t.Errorf("stream alterado com overall desligado:\nwant: %q\ngot:  %q", want, got)
	}
}

// TestProxy_StreamingOverallTimeoutAfterCommit valida o teto positivo: a parte
// já entregue é preservada e o aborto vira envelope OpenAI + DONE explícitos.
func TestProxy_StreamingOverallTimeoutAfterCommit(t *testing.T) {
	const firstChunk = "data: {\"choices\":[{\"delta\":{\"content\":\"parcial\"}}]}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(firstChunk))
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	srv, cfg := newTestServer(t, upstream.URL)
	cfg.UpstreamOverallTimeout = 60 * time.Millisecond
	srv.streamCfg.Overall = cfg.UpstreamOverallTimeout
	rec := serveStreamingRequest(srv)

	body := rec.Body.String()
	if !strings.HasPrefix(body, firstChunk) {
		t.Fatalf("conteúdo parcial não foi preservado: %q", body)
	}
	assertTerminalStreamError(t, body, "stream_overall_timeout")
	if strings.Contains(body, "context deadline exceeded") {
		t.Errorf("erro interno vazou no SSE: %q", body)
	}
}

// TestProxy_StreamingIdleTimeoutAfterCommit mantém a proteção contra stream
// travado e comunica o timeout sem fabricar finish_reason.
func TestProxy_StreamingIdleTimeoutAfterCommit(t *testing.T) {
	const firstChunk = "data: {\"choices\":[{\"delta\":{\"content\":\"antes da pausa\"}}]}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(firstChunk))
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	srv, cfg := newTestServer(t, upstream.URL)
	cfg.UpstreamOverallTimeout = 500 * time.Millisecond
	cfg.UpstreamIdleChunkTimeout = 40 * time.Millisecond
	srv.streamCfg.Overall = cfg.UpstreamOverallTimeout
	srv.streamCfg.Idle = cfg.UpstreamIdleChunkTimeout
	rec := serveStreamingRequest(srv)

	body := rec.Body.String()
	if !strings.HasPrefix(body, firstChunk) {
		t.Fatalf("conteúdo parcial não foi preservado: %q", body)
	}
	assertTerminalStreamError(t, body, "stream_idle_timeout")
}

// TestProxy_StreamingReadErrorAfterCommit não mistura o evento terminal a uma
// moldura parcial e nunca expõe o erro cru do provedor.
func TestProxy_StreamingReadErrorAfterCommit(t *testing.T) {
	const partialFrame = `data: {"choices":[{"delta":{"content":"parcial"}`
	providerErr := errors.New("provider secret sk-provider-sensitive: read failed")
	unblock := make(chan struct{})
	body := &controlledStreamBody{first: []byte(partialFrame), unblock: unblock, err: providerErr}
	rec := &writeNotifyingRecorder{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{}, 1)}
	srv, cfg := newTestServer(t, "http://unused.example")
	cfg.UpstreamOverallTimeout = 0
	srv.streamCfg.Overall = 0
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	resultCh := make(chan streamResult, 1)
	go func() {
		resultCh <- srv.handleUpstreamResponse(rec, context.Background(), resp, true, srv.streamCfg)
	}()

	select {
	case <-rec.wrote:
		close(unblock) // só interrompe depois que o proxy fez commit no cliente
	case <-time.After(2 * time.Second):
		t.Fatal("proxy não escreveu o chunk parcial")
	}
	var result streamResult
	select {
	case result = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy não terminou após erro de leitura")
	}

	if !result.Committed || result.Err == nil {
		t.Errorf("result = %+v, want committed com erro", result)
	}
	got := rec.Body.String()
	if !strings.HasPrefix(got, partialFrame+"\n\ndata: {\"error\":") {
		t.Errorf("evento terminal misturado à moldura parcial: %q", got)
	}
	assertTerminalStreamError(t, got, "stream_interrupted")
	if strings.Contains(got, providerErr.Error()) || strings.Contains(got, "sk-provider-sensitive") {
		t.Errorf("erro cru do provedor vazou no SSE: %q", got)
	}
}

// TestProxy_StreamingClientCancelAfterCommit garante que desistência do cliente
// não recebe erro artificial. A não-penalização da chave é coberta no wrapper.
func TestProxy_StreamingClientCancelAfterCommit(t *testing.T) {
	const firstChunk = "data: {\"choices\":[{\"delta\":{\"content\":\"parcial\"}}]}\n\n"
	unblock := make(chan struct{})
	body := &controlledStreamBody{first: []byte(firstChunk), unblock: unblock, err: context.Canceled}
	rec := &writeNotifyingRecorder{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{}, 1)}
	srv, cfg := newTestServer(t, "http://unused.example")
	cfg.UpstreamOverallTimeout = 0
	srv.streamCfg.Overall = 0
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan streamResult, 1)
	go func() {
		resultCh <- srv.handleUpstreamResponse(rec, ctx, resp, true, srv.streamCfg)
	}()

	select {
	case <-rec.wrote:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("proxy não escreveu o primeiro chunk")
	}
	var result streamResult
	select {
	case result = <-resultCh:
		close(unblock) // libera a goroutine leitora após o retorno do stream
	case <-time.After(2 * time.Second):
		t.Fatal("proxy não terminou após cancelamento")
	}

	if !result.Committed || !errors.Is(result.Err, context.Canceled) {
		t.Errorf("result = %+v, want committed com context.Canceled", result)
	}
	if got := rec.Body.String(); got != firstChunk {
		t.Errorf("cancelamento gerou evento artificial:\nwant: %q\ngot:  %q", firstChunk, got)
	}
}

// TestProxy_StreamingNormalEOFNoArtificialError: EOF normal encerra sem DONE ou
// erro inventado pelo proxy; somente os bytes do provedor são entregues.
func TestProxy_StreamingNormalEOFNoArtificialError(t *testing.T) {
	const upstreamBody = "data: {\"choices\":[{\"delta\":{\"content\":\"fim\"}}]}\n\n"
	srv, _ := newTestServer(t, "http://unused.example")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}
	rec := httptest.NewRecorder()
	result := srv.handleUpstreamResponse(rec, context.Background(), resp, true, srv.streamCfg)
	if result.Err != nil {
		t.Fatalf("EOF normal retornou erro: %v", result.Err)
	}
	if got := rec.Body.String(); got != upstreamBody {
		t.Errorf("EOF normal alterou o body:\nwant: %q\ngot:  %q", upstreamBody, got)
	}
}

// TestProxy_StreamingClientCancel propagação de cancelamento do cliente.
// Quando o cliente desconecta (ctx cancelado), o upstream DEVE parar de receber.
//
// Versão simplificada: validamos apenas que o proxy não trava quando o ctx é
// cancelado. Verificação detalhada de "poupança de tokens no provedor" exigiria
// instrumentar o mock para contar reads após cancelamento (exercício futuro).
func TestProxy_StreamingClientCancel(t *testing.T) {
	upstreamHit := make(chan struct{}, 1)
	upstreamDone := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		upstreamHit <- struct{}{}
		// Fica enviando chunks até o ctx cancelar.
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				upstreamDone <- struct{}{}
				return
			case <-ticker.C:
				_, err := w.Write([]byte("data: {\"choices\":[]}\n\n"))
				if err != nil {
					upstreamDone <- struct{}{}
					return
				}
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")

	// Executa em goroutine; cancelamos após receber primeiro chunk.
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.Handler().ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-upstreamHit:
		// upstream começou a responder — cancela cliente.
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("upstream não foi chamado em 2s")
	}

	// Espera o proxy terminar (deve terminar rápido após cancel).
	select {
	case <-done:
		// OK.
	case <-time.After(3 * time.Second):
		t.Fatal("proxy não terminou 3s após cancel do cliente (leak de goroutine?)")
	}
}

// TestProxy_AuthMissing sem Authorization → 401.
func TestProxy_AuthMissing(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"x"}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// TestProxy_AuthMalformed Authorization sem Bearer → 401.
func TestProxy_AuthMalformed(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"x"}`))
	req.Header.Set("Authorization", "Token xyz") // não é "Bearer ..."
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// TestProxy_BodyTooLarge excedendo max → 413.
func TestProxy_BodyTooLarge(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	srv.maxBodyBytes = 100 // força limite baixo p/ teste
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(strings.Repeat("x", 500)))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
}

// TestProxy_InvalidJSON body não-JSON → 400.
func TestProxy_InvalidJSON(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`not json at all`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// TestProxy_MissingModel JSON válido mas sem "model" → 400.
func TestProxy_MissingModel(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// TestProxy_HealthzReadyz endpoints de health respondem 200 sem auth.
func TestProxy_HealthzReadyz(t *testing.T) {
	srv, _ := newTestServer(t, "http://unused.example")
	for _, path := range []string{"/healthz", "/readyz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s status = %d, want 200", path, rec.Code)
		}
	}
}

// TestProxy_UpstreamErrorRepassado provedor retorna 429 → proxy repassa ao cliente.
// SDKs OpenAI conseguem interpretar o 429 e fazer retry automático.
func TestProxy_UpstreamErrorRepassado(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"slow down"}}`))
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 (repassado)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "slow down") {
		t.Errorf("body não contém mensagem do provedor: %s", rec.Body.String())
	}
}

// TestProxy_RequestBodyPreserved valida que o body ORIGINAL (bytes) é repassado
// sem re-serialização. Provedor mock recebe exatamente os mesmos bytes.
func TestProxy_RequestBodyPreserved(t *testing.T) {
	// Body propositalmente com espaços e keys em ordem não-canônica — se o proxy
	// re-serializar, o JSON minificado será diferente.
	originalBody := `{  "model" : "deepseek-chat" , "messages" : [ { "role" : "user" , "content" : "hi" } ] }`

	var receivedBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		receivedBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t, upstream.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(originalBody))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if receivedBody != originalBody {
		t.Errorf("body NÃO foi preservado!\nwant: %q\ngot:  %q", originalBody, receivedBody)
	}
}

// TestProxy_UserAgentOverride valida override global do provider.
func TestProxy_UserAgentOverride(t *testing.T) {
	var receivedUA string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		DevMode:                       true,
		UpstreamOverallTimeout:        5 * time.Second,
		UpstreamFirstByteTimeout:      2 * time.Second,
		UpstreamIdleChunkTimeout:      2 * time.Second,
		UpstreamResponseHeaderTimeout: 2 * time.Second,
		RequestBodyMaxBytes:           1024 * 1024,
	}
	ua := "MyCustomAgent/1.0"
	provider := domain.Provider{
		ID: 1, OrgID: domain.DefaultOrganizationID,
		Name: "Test", Slug: "test", BaseURL: upstream.URL,
		APISpec: "openai", IsActive: true,
		UserAgentGlobal: &ua,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(cfg, logger,
		acceptAllTokenValidator{},
		staticKeyResolver{provider: provider, key: domain.ProviderKey{Status: domain.KeyStatusEnabled}, value: []byte("k")},
		http.DefaultClient)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"x","messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if receivedUA != "MyCustomAgent/1.0" {
		t.Errorf("User-Agent = %q, want %q", receivedUA, "MyCustomAgent/1.0")
	}
}

// --- Failover chain (stub) ---

// stubFailoverChain implementa FailoverExecuter devolvendo um resultado fixo,
// para testar como o proxy traduz o resultado do chain em resposta HTTP.
type stubFailoverChain struct {
	committed bool
	err       error
	calls     int
}

func (s *stubFailoverChain) ExecuteProxyRequest(
	_ context.Context, _ http.ResponseWriter, _ *http.Request, _ []byte,
	_ upstreamRequestSpec, _ *domain.User, _ string,
) (bool, error) {
	s.calls++
	return s.committed, s.err
}

// TestProxy_FailoverChainResultTranslation (#43): como o proxy traduz o
// resultado do chain.
//
// Cancelamento (context.Canceled) significa que o cliente já foi embora —
// antes de qualquer byte ou no meio da resposta: a conexão está fechada — não
// escreve 502, não registra métrica fantasma e loga em Debug. Qualquer outro
// erro (DeadlineExceeded, esgotamento) é falha real para um cliente ainda
// conectado: Warn, e 502 quando nada foi escrito (como antes).
func TestProxy_FailoverChainResultTranslation(t *testing.T) {
	tests := []struct {
		name      string
		committed bool
		err       error
		// wantWrite: proxy deve escrever uma resposta (502) ao cliente.
		wantWrite bool
		// wantLog / notWantLog: trechos esperados/proibidos no log.
		wantLog    string
		notWantLog string
	}{
		{
			name:       "cliente cancelou antes do commit",
			committed:  false,
			err:        context.Canceled,
			wantWrite:  false,
			wantLog:    "client cancelled before commit",
			notWantLog: "failover chain completed with error",
		},
		{
			name:       "cliente cancelou no meio da resposta",
			committed:  true,
			err:        context.Canceled,
			wantWrite:  false,
			wantLog:    "client cancelled during response",
			notWantLog: "failover chain completed with error",
		},
		{
			name:       "overall estourou antes do commit",
			committed:  false,
			err:        context.DeadlineExceeded,
			wantWrite:  true,
			wantLog:    "failover chain completed with error",
			notWantLog: "client cancelled",
		},
		{
			name:      "overall estourou no meio da resposta",
			committed: true,
			err:       context.DeadlineExceeded,
			// Já committed: nada a escrever, mas continua sendo Warn.
			wantWrite:  false,
			wantLog:    "failover chain completed with error",
			notWantLog: "client cancelled",
		},
		{
			name:       "todas as chaves falharam",
			committed:  false,
			err:        errors.New("all keys exhausted in failover chain"),
			wantWrite:  true,
			wantLog:    "failover chain completed with error",
			notWantLog: "client cancelled",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t, "http://unused.example")
			stub := &stubFailoverChain{committed: tc.committed, err: tc.err}
			srv.SetFailoverChain(stub)

			// Logger em nível Debug capturado em buffer para validar o log.
			var logs bytes.Buffer
			srv.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"deepseek-chat","messages":[]}`))
			req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if stub.calls != 1 {
				t.Fatalf("chain chamado %d vezes, want 1", stub.calls)
			}
			if tc.wantWrite {
				if rec.Code != http.StatusBadGateway {
					t.Errorf("status = %d, want 502", rec.Code)
				}
			} else {
				// httptest.NewRecorder inicia com Code 200 e nunca chama
				// WriteHeader se o proxy não escreve nada.
				if rec.Code == http.StatusBadGateway {
					t.Errorf("proxy escreveu 502 sem resposta a dar; body = %q", rec.Body.String())
				}
				if rec.Body.Len() != 0 {
					t.Errorf("corpo não está vazio: %q", rec.Body.String())
				}
				if rec.Header().Get("Content-Type") != "" {
					t.Errorf("headers escritos sem resposta a dar: %v", rec.Header())
				}
			}
			if tc.wantLog != "" && !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("log deveria conter %q; got:\n%s", tc.wantLog, logs.String())
			}
			if tc.notWantLog != "" && strings.Contains(logs.String(), tc.notWantLog) {
				t.Errorf("log NÃO deveria conter %q; got:\n%s", tc.notWantLog, logs.String())
			}
		})
	}
}
