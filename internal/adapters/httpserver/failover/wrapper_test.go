package failover

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/httpserver/proxy"
	"github.com/hacklabr/ai-pool/internal/config"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Testes de integração: proxy.Server + ChainWrapper + routing.FailoverChain
// reais contra um upstream httptest.
//
// Os testes unitários do chain (routing/failover_test.go) mockam HandleResponse.
// Aqui exercitamos o caminho REAL do streaming (streamSSE) nos dois cenários
// da issue #43: first-byte timeout com failover, e cliente que desconecta
// antes do primeiro chunk. O corpo "pendurado" do provedor é o que
// diferencia estes testes dos mocks — é nele que um drain bloquearia.
// =============================================================================

// --- Stubs mínimos (os de proxy/server_test.go não são exportados) ---

type acceptAllValidator struct{}

func (acceptAllValidator) Validate(_ context.Context, _ string) (*domain.User, *domain.APIToken, error) {
	user := &domain.User{ID: 1, OrgID: domain.DefaultOrganizationID, Username: "tester",
		Role: domain.RoleUser, Status: domain.UserStatusActive}
	tok := &domain.APIToken{ID: 10, UserID: user.ID, OrgID: user.OrgID,
		KeyID: "TESTTEST", Status: domain.APITokenStatusActive}
	return user, tok, nil
}

type unusedKeyResolver struct{}

func (unusedKeyResolver) ResolveKey(context.Context, domain.OrganizationID, string) (*domain.KeyResolution, error) {
	return nil, errors.New("keyResolver não é usado quando o failover chain está injetado")
}

// seqRoutingEngine devolve chaves em sequência (respeitando exclude) e
// captura OnKeyFailed/OnKeyConcurrencyRefused/OnKeySucceeded.
type seqRoutingEngine struct {
	mu        sync.Mutex
	queue     []*domain.KeyResolution
	idx       int
	failed    []domain.ID
	refused   []domain.ID
	succeeded domain.ID
}

func (e *seqRoutingEngine) ResolveKey(context.Context, domain.OrganizationID, string) (*domain.KeyResolution, error) {
	return nil, errors.New("not used")
}

func (e *seqRoutingEngine) ResolveKeyWithAffinity(
	_ context.Context, _ domain.OrganizationID, _ domain.ID, _ string, _ string, exclude []domain.ID,
) (*domain.KeyResolution, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.idx < len(e.queue) {
		res := e.queue[e.idx]
		e.idx++
		excluded := false
		for _, id := range exclude {
			if id == res.Key.ID {
				excluded = true
				break
			}
		}
		if !excluded {
			return res, nil
		}
	}
	return nil, domain.ErrNoKeysAvailable
}

func (e *seqRoutingEngine) OnKeySucceeded(_ context.Context, _ domain.OrganizationID, _ domain.ID, _ string, keyID domain.ID, _ int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.succeeded = keyID
	return nil
}

func (e *seqRoutingEngine) OnKeyFailed(_ context.Context, _ domain.OrganizationID, keyID domain.ID, _ domain.ID, _ string, _ int, _ []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failed = append(e.failed, keyID)
	return nil
}

func (e *seqRoutingEngine) OnKeyConcurrencyRefused(_ context.Context, _ domain.OrganizationID, keyID domain.ID, _ domain.ID, _ string, _ int, _ []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refused = append(e.refused, keyID)
	return nil
}

func (e *seqRoutingEngine) snapshot() (failed []domain.ID, succeeded domain.ID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]domain.ID{}, e.failed...), e.succeeded
}

// hungSSEHandler responde 200 + headers SSE e NUNCA envia byte do corpo
// (reproduz o first-byte timeout: o provedor aceitou e travou).
func hungSSEHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

// chunkedSSEHandler responde 200 + 2 chunks SSE e encerra.
func chunkedSSEHandler(w http.ResponseWriter, _ *http.Request) {
	f := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"olá\"}}]}\n\n"))
	f.Flush()
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	f.Flush()
}

// countingUsageCollector guarda os UsageEvent entregues ao Server, para
// contar quantas linhas de uso UMA requisição produz.
type countingUsageCollector struct {
	mu     sync.Mutex
	events []domain.UsageEvent
}

func (c *countingUsageCollector) Record(ev domain.UsageEvent) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return true
}

func (c *countingUsageCollector) Start(context.Context) {}

func (c *countingUsageCollector) Close() error { return nil }

func (c *countingUsageCollector) snapshot() []domain.UsageEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]domain.UsageEvent{}, c.events...)
}

// newProxyWithChain monta Server + ChainWrapper + FailoverChain reais com um
// engine de duas chaves apontando para o upstream dado. O coletor de uso
// devolvido recebe tudo que o wrapper registrar.
func newProxyWithChain(t *testing.T, upstreamURL string) (*proxy.Server, *seqRoutingEngine, *config.Config, *countingUsageCollector) {
	t.Helper()
	cfg := &config.Config{
		DevMode:                       true,
		UpstreamOverallTimeout:        5 * time.Second,
		UpstreamFirstByteTimeout:      200 * time.Millisecond,
		UpstreamIdleChunkTimeout:      2 * time.Second,
		UpstreamResponseHeaderTimeout: 2 * time.Second,
		RequestBodyMaxBytes:           1 << 20,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := proxy.NewServer(cfg, logger, acceptAllValidator{}, unusedKeyResolver{}, http.DefaultClient)
	usage := &countingUsageCollector{}
	server.SetUsageCollector(usage)

	newKey := func(id int64) *domain.KeyResolution {
		return &domain.KeyResolution{
			Provider:       domain.Provider{ID: 1, Slug: "test", BaseURL: upstreamURL, APISpec: "openai"},
			Key:            domain.ProviderKey{ID: domain.ID(id), ProviderID: 1, Status: domain.KeyStatusEnabled},
			DecryptedValue: []byte("secret"),
		}
	}
	engine := &seqRoutingEngine{queue: []*domain.KeyResolution{newKey(1), newKey(2)}}
	backoff := routing.BackoffConfig{Base: time.Millisecond, Cap: 5 * time.Millisecond}
	server.SetFailoverChain(NewChainWrapper(engine, server, http.DefaultClient, backoff, logger))
	return server, engine, cfg, usage
}

func streamRequest(ctx context.Context) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-aipp-TESTTEST-"+strings.Repeat("x", domain.SecretLength))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// TestChainWrapper_FailoverOnFirstByteTimeout (#43, RF-01): a chave 1 responde
// 2xx e trava sem enviar byte algum; o chain penaliza essa chave, tenta a
// chave 2 e o cliente recebe a resposta dela — imediatamente após o
// first-byte timeout, não após o overall timeout (que seria o efeito de um
// drain do corpo pendurado) e não um 502. A requisição produz EXATAMENTE um
// registro de uso (o da tentativa boa): a tentativa que falhou antes do
// commit não entrega nada ao cliente e não pode gravar uma linha com
// status_code=0.
func TestChainWrapper_FailoverOnFirstByteTimeout(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			hungSSEHandler(w, r)
			return
		}
		chunkedSSEHandler(w, r)
	}))
	defer upstream.Close()

	server, engine, cfg, usage := newProxyWithChain(t, upstream.URL)
	rec := httptest.NewRecorder()

	start := time.Now()
	server.Handler().ServeHTTP(rec, streamRequest(context.Background()))
	elapsed := time.Since(start)

	if hits.Load() != 2 {
		t.Fatalf("upstream atingido %d vezes, want 2 (chave 1 travou, chave 2 respondeu)", hits.Load())
	}
	if elapsed > cfg.UpstreamFirstByteTimeout+2*time.Second {
		t.Fatalf("levou %v; o failover deveria acontecer logo após o first-byte timeout (%v), não após o overall (%v)",
			elapsed, cfg.UpstreamFirstByteTimeout, cfg.UpstreamOverallTimeout)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (resposta da chave 2); body = %q", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"olá", "[DONE]"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("body não contém %q: %q", want, rec.Body.String())
		}
	}
	failed, succeeded := engine.snapshot()
	if len(failed) != 1 || failed[0] != 1 {
		t.Errorf("OnKeyFailed = %v, want [1] (chave que travou é penalizada)", failed)
	}
	if succeeded != 2 {
		t.Errorf("OnKeySucceeded = %v, want 2", succeeded)
	}

	// Uso: só a tentativa que respondeu ao cliente vira linha — nunca a
	// tentativa pré-commit falha (status_code=0) nem as duas.
	events := usage.snapshot()
	if len(events) != 1 {
		t.Fatalf("registros de uso = %d, want 1 (só a tentativa entregue); got %+v", len(events), events)
	}
	if sc := events[0].StatusCode; sc == nil || *sc != http.StatusOK {
		t.Errorf("status_code do registro = %v, want 200", sc)
	}
	if events[0].KeyID != 2 {
		t.Errorf("key_id do registro = %v, want 2 (chave que respondeu)", events[0].KeyID)
	}
}

// TestChainWrapper_ClientCancelBeforeFirstChunkDoesNotPenalizeKey (#43,
// RF-03): a chave responde 2xx e trava; o cliente desconecta antes do
// primeiro chunk. O chain devolve context.Canceled SEM penalizar a chave e
// SEM tentar a próxima; o proxy não escreve 502; e nada foi entregue, então
// nenhum uso é registrado.
func TestChainWrapper_ClientCancelBeforeFirstChunkDoesNotPenalizeKey(t *testing.T) {
	upstreamHit := make(chan struct{}, 1)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		upstreamHit <- struct{}{}
		<-r.Context().Done()
	}))
	defer upstream.Close()

	server, engine, _, usage := newProxyWithChain(t, upstream.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.Handler().ServeHTTP(rec, streamRequest(ctx))
	}()

	select {
	case <-upstreamHit:
		cancel() // cliente vai embora com o provedor travado
	case <-time.After(2 * time.Second):
		t.Fatal("upstream não foi chamado em 2s")
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy não terminou 3s após o cancel do cliente (leak de goroutine?)")
	}

	if hits.Load() != 1 {
		t.Errorf("upstream atingido %d vezes, want 1 (sem failover após cancelamento)", hits.Load())
	}
	if rec.Code == http.StatusBadGateway {
		t.Errorf("proxy escreveu 502 para um cliente que já desconectou; body = %q", rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("corpo não está vazio: %q", rec.Body.String())
	}
	failed, succeeded := engine.snapshot()
	if len(failed) != 0 {
		t.Errorf("OnKeyFailed = %v, want vazio (cancelamento não penaliza a chave)", failed)
	}
	if succeeded != 0 {
		t.Errorf("OnKeySucceeded = %v, want 0", succeeded)
	}
	if events := usage.snapshot(); len(events) != 0 {
		t.Errorf("registros de uso = %d, want 0 (nada foi entregue ao cliente); got %+v", len(events), events)
	}
}
