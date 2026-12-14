package routing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do FailoverChain — orquestrador stateful.
//
// Estratégia: mock RoutingEngine + mock SendUpstreamFunc permitem testar a
// LÓGICA do chain (classificação, exclusão, backoff, committed, esgotamento)
// sem DB/HTTP real.
// =============================================================================

// --- Mocks ---

// mockRoutingEngine implementa domain.RoutingEngine para testes.
// Retorna chaves em sequência configurada e captura callbacks.
type mockRoutingEngine struct {
	mu sync.Mutex
	// chaves a retornar em sequência (uma por ResolveKeyWithAffinity).
	queue      []*domain.KeyResolution
	resolveIdx int
	// captura:
	triedKeys    []domain.ID
	succeededKey domain.ID
	failedKeys   []failedKeyInfo
}

type failedKeyInfo struct {
	KeyID      domain.ID
	StatusCode int
	BodyLen    int
}

func (m *mockRoutingEngine) ResolveKey(_ context.Context, _ domain.OrganizationID, _ string) (*domain.KeyResolution, error) {
	return nil, errors.New("not used in tests")
}

func (m *mockRoutingEngine) ResolveKeyWithAffinity(
	_ context.Context,
	_ domain.OrganizationID,
	_ domain.ID,
	_ string,
	_ string,
	exclude []domain.ID,
) (*domain.KeyResolution, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Captura exclude (para validar que chain excluiu corretamente).
	m.triedKeys = append([]domain.ID{}, exclude...)

	// Pega próxima chave não excluída.
	for m.resolveIdx < len(m.queue) {
		res := m.queue[m.resolveIdx]
		m.resolveIdx++
		if res == nil {
			continue
		}
		// Verifica se está excluída.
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

func (m *mockRoutingEngine) OnKeySucceeded(_ context.Context, _ domain.OrganizationID, _ domain.ID, _ string, keyID domain.ID, _ int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.succeededKey = keyID
	return nil
}

func (m *mockRoutingEngine) OnKeyFailed(_ context.Context, _ domain.OrganizationID, keyID domain.ID, _ domain.ID, _ string, statusCode int, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failedKeys = append(m.failedKeys, failedKeyInfo{
		KeyID: keyID, StatusCode: statusCode, BodyLen: len(body),
	})
	return nil
}

// makeKeyResolution helper para criar KeyResolution de teste.
func makeKeyResolution(keyID int64) *domain.KeyResolution {
	return &domain.KeyResolution{
		Provider:       domain.Provider{ID: 1, Slug: "test", BaseURL: "http://unused", APISpec: "openai"},
		Key:            domain.ProviderKey{ID: domain.ID(keyID), ProviderID: 1, Status: domain.KeyStatusEnabled},
		DecryptedValue: []byte("secret"),
	}
}

// makeChain helper comum.
func makeChain(engine domain.RoutingEngine) *FailoverChain {
	return NewFailoverChain(engine, BackoffConfig{
		Base: 1 * time.Millisecond, // reduz tempo de teste
		Cap:  5 * time.Millisecond,
	}, discardLogger())
}

// --- Testes ---

func TestFailoverChain_SuccessFirstTry(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{makeKeyResolution(1)}}
	chain := makeChain(engine)

	var sentReqs []*http.Request
	send := func(_ context.Context, req *http.Request) UpstreamOutcome {
		sentReqs = append(sentReqs, req)
		// Simula resposta 200 OK.
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Header:     make(http.Header),
		}}
	}

	var handledResp *http.Response
	var handlerCalled bool

	result := chain.Execute(context.Background(), ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test-model",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, resp *http.Response, _ *domain.KeyResolution) (bool, error) {
			handledResp = resp
			handlerCalled = true
			return true, nil
		},
	}, send)

	if result.Err != nil {
		t.Fatalf("unexpected err: %v", result.Err)
	}
	if !handlerCalled {
		t.Error("HandleResponse should be called on success")
	}
	if handledResp == nil {
		t.Error("handled resp is nil")
	}
	if result.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", result.Attempts)
	}
	if engine.succeededKey != 1 {
		t.Errorf("OnKeySucceeded not called with key 1; got %v", engine.succeededKey)
	}
	if len(engine.failedKeys) != 0 {
		t.Errorf("should not have failed keys; got %d", len(engine.failedKeys))
	}
}

func TestFailoverChain_FailsOverOn429(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
	}}
	chain := makeChain(engine)

	sendCount := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sendCount++
		if sendCount == 1 {
			// Primeira tentativa: 429 → retryable.
			return UpstreamOutcome{Resp: &http.Response{
				StatusCode: 429,
				Body:       io.NopCloser(strings.NewReader(`rate limited`)),
				Header:     make(http.Header),
			}}
		}
		// Segunda: 200 OK.
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Header:     make(http.Header),
		}}
	}

	result := chain.Execute(context.Background(), ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, nil
		},
	}, send)

	if result.Err != nil {
		t.Fatalf("err: %v", result.Err)
	}
	if result.Attempts != 2 {
		t.Errorf("attempts = %d, want 2 (failover)", result.Attempts)
	}
	if len(engine.failedKeys) != 1 {
		t.Errorf("should record 1 failed key; got %d", len(engine.failedKeys))
	}
	if engine.failedKeys[0].KeyID != 1 {
		t.Errorf("failed key should be 1; got %v", engine.failedKeys[0].KeyID)
	}
	if engine.succeededKey != 2 {
		t.Errorf("succeeded key should be 2; got %v", engine.succeededKey)
	}
}

func TestFailoverChain_ExhaustsAllKeys(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
		makeKeyResolution(3),
	}}
	chain := makeChain(engine)

	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		// Sempre 429.
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 429,
			Body:       io.NopCloser(strings.NewReader(`rate limited`)),
			Header:     make(http.Header),
		}}
	}

	result := chain.Execute(context.Background(), ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			t.Error("HandleResponse should NOT be called when all keys fail")
			return false, nil
		},
	}, send)

	if !errors.Is(result.Err, ErrAllKeysExhausted) {
		t.Errorf("err = %v, want ErrAllKeysExhausted", result.Err)
	}
	if result.Attempts != 3 {
		t.Errorf("attempts = %d, want 3", result.Attempts)
	}
	if len(engine.failedKeys) != 3 {
		t.Errorf("should record 3 failures; got %d", len(engine.failedKeys))
	}
	if result.Committed {
		t.Error("should NOT be committed (no success)")
	}
}

func TestFailoverChain_ClientErrorDoesNotFailOver(t *testing.T) {
	// 400 bad request → NÃO dispara failover. Resposta é repassada ao cliente.
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2), // nunca deveria ser usado
	}}
	chain := makeChain(engine)

	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 400,
			Body:       io.NopCloser(strings.NewReader(`{"error":"bad request"}`)),
			Header:     make(http.Header),
		}}
	}

	result := chain.Execute(context.Background(), ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, nil
		},
	}, send)

	if result.Err != nil {
		t.Errorf("err = %v, want nil (client error repassed)", result.Err)
	}
	if result.Attempts != 1 {
		t.Errorf("attempts = %d, want 1 (no failover on 400)", result.Attempts)
	}
	if !result.Committed {
		t.Error("should be committed (client error response)")
	}
	if len(engine.failedKeys) != 0 {
		t.Errorf("should not record failure for client error; got %d", len(engine.failedKeys))
	}
}

func TestFailoverChain_NetworkErrorIsRetryable(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
	}}
	chain := makeChain(engine)

	sendCount := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sendCount++
		if sendCount == 1 {
			return UpstreamOutcome{Resp: nil, Err: errors.New("connection refused")}
		}
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Header:     make(http.Header),
		}}
	}

	result := chain.Execute(context.Background(), ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, nil
		},
	}, send)

	if result.Err != nil {
		t.Fatalf("err: %v", result.Err)
	}
	if result.Attempts != 2 {
		t.Errorf("attempts = %d, want 2", result.Attempts)
	}
	if len(engine.failedKeys) != 1 {
		t.Errorf("should record 1 failure (network); got %d", len(engine.failedKeys))
	}
	if engine.failedKeys[0].StatusCode != 0 {
		t.Errorf("network failure statusCode = %d, want 0", engine.failedKeys[0].StatusCode)
	}
}

func TestFailoverChain_RespectsContextCancellation(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
	}}
	chain := makeChain(engine)

	// Backoff grande: se o chain tentasse esperar antes de parar, o teste
	// travaria até o timeout do select — ele deve parar antes do backoff.
	chain.backoff = BackoffConfig{Base: 1 * time.Second, Cap: 5 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sendCount := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sendCount++
		// Primeira tentativa: 429, mas o cliente vai embora junto.
		cancel() // cancela contexto durante a primeira resposta
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 429,
			Body:       io.NopCloser(strings.NewReader(`rate limited`)),
			Header:     make(http.Header),
		}}
	}

	result := chain.Execute(ctx, ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, nil
		},
	}, send)

	if result.Err == nil {
		t.Error("expected err from cancelled context")
	}
	if !errors.Is(result.Err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", result.Err)
	}
	// #43: o cliente sair não é erro da chave — o 429 não conta para o
	// auto-disable, e nenhuma segunda tentativa acontece.
	if len(engine.failedKeys) != 0 {
		t.Errorf("OnKeyFailed não deve ser chamado com ctx cancelado; failedKeys = %v", engine.failedKeys)
	}
	if sendCount != 1 {
		t.Errorf("send = %d, want 1 (sem nova tentativa após cancelamento)", sendCount)
	}
	if engine.resolveIdx != 1 {
		t.Errorf("resolveIdx = %d, want 1 (nenhuma segunda resolução)", engine.resolveIdx)
	}
}

// closeTrackingBody registra o Close para assertar que o chain não vaza
// conexões ao upstream.
type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

// okOutcome é uma resposta 200 com body rastreável.
func okOutcome() UpstreamOutcome {
	return UpstreamOutcome{Resp: &http.Response{
		StatusCode: 200,
		Body:       &closeTrackingBody{Reader: strings.NewReader(`{"ok":true}`)},
		Header:     make(http.Header),
	}}
}

// execOpts monta ExecuteOptions com BuildRequest padrão e o HandleResponse dado.
func execOpts(handle func(ctx context.Context, resp *http.Response, res *domain.KeyResolution) (bool, error)) ExecuteOptions {
	return ExecuteOptions{
		OrgID: 1, UserID: 1, Model: "test",
		BuildRequest: func(_ context.Context, _ *domain.KeyResolution) (*http.Request, error) {
			return httptest.NewRequest("POST", "/v1/x", nil), nil
		},
		HandleResponse: handle,
	}
}

// TestFailoverChain_ClientCancelDoesNotPenalizeKey (#43): cancelamento do
// contexto — cliente desconectou ou overall estourou — em qualquer ponto da
// tentativa (no envio, ou no stream antes/depois do primeiro chunk) NÃO é
// erro da chave: sem OnKeyFailed, sem backoff, sem segunda resolução. O erro
// volta SEM wrap para o proxy decidir (Canceled → não escreve 502).
func TestFailoverChain_ClientCancelDoesNotPenalizeKey(t *testing.T) {
	tests := []struct {
		name          string
		send          func(cancel context.CancelFunc) UpstreamOutcome
		handle        func(t *testing.T, cancel context.CancelFunc) (bool, error)
		wantCommitted bool
	}{
		{
			name: "erro de rede no envio (http.Client devolve o ctx)",
			send: func(cancel context.CancelFunc) UpstreamOutcome {
				cancel()
				return UpstreamOutcome{Err: context.Canceled}
			},
			handle: func(t *testing.T, _ context.CancelFunc) (bool, error) {
				t.Error("HandleResponse não deve ser chamada em erro de rede")
				return false, nil
			},
		},
		{
			name: "2xx, cliente desconecta antes do primeiro chunk",
			send: func(context.CancelFunc) UpstreamOutcome { return okOutcome() },
			handle: func(_ *testing.T, cancel context.CancelFunc) (bool, error) {
				cancel()
				return false, context.Canceled
			},
		},
		{
			name: "2xx, cliente desconecta após o primeiro chunk",
			send: func(context.CancelFunc) UpstreamOutcome { return okOutcome() },
			handle: func(_ *testing.T, cancel context.CancelFunc) (bool, error) {
				cancel()
				return true, context.Canceled
			},
			wantCommitted: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
				makeKeyResolution(1),
				makeKeyResolution(2),
			}}
			chain := makeChain(engine)
			chain.backoff = BackoffConfig{Base: 1 * time.Second, Cap: 5 * time.Second}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var lastResp *http.Response
			sendCount := 0
			result := chain.Execute(ctx, execOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
				return tc.handle(t, cancel)
			}), func(_ context.Context, _ *http.Request) UpstreamOutcome {
				sendCount++
				out := tc.send(cancel)
				lastResp = out.Resp
				return out
			})

			if sendCount != 1 {
				t.Errorf("send = %d, want 1 (sem nova tentativa após cancelamento)", sendCount)
			}
			if result.Attempts != 1 {
				t.Errorf("attempts = %d, want 1", result.Attempts)
			}
			if len(engine.failedKeys) != 0 {
				t.Errorf("OnKeyFailed não deve ser chamado; failedKeys = %v", engine.failedKeys)
			}
			if engine.succeededKey != 0 {
				t.Errorf("OnKeySucceeded não deve ser chamado; got key %v", engine.succeededKey)
			}
			if engine.resolveIdx != 1 {
				t.Errorf("resolveIdx = %d, want 1 (nenhuma segunda resolução)", engine.resolveIdx)
			}
			if result.Committed != tc.wantCommitted {
				t.Errorf("Committed = %v, want %v", result.Committed, tc.wantCommitted)
			}
			if result.Err != context.Canceled {
				t.Errorf("err = %#v, want exatamente context.Canceled (sem wrap)", result.Err)
			}
			if lastResp != nil {
				if tb, ok := lastResp.Body.(*closeTrackingBody); !ok || !tb.closed {
					t.Error("body da resposta 2xx deveria ter sido fechado pelo chain")
				}
			}
		})
	}
}

// TestFailoverChain_FailoverOn2xxBeforeCommit (#43, RF-01): provedor responde
// 2xx mas HandleResponse falha ANTES de commitar (ex.: first-byte timeout)
// com o contexto vivo. É erro do provedor: a chave é penalizada (statusCode=0
// e a mensagem do erro no corpo) e o chain tenta a próxima, que responde ao
// cliente. Antes o chain desistia na hora e o proxy escrevia 502.
func TestFailoverChain_FailoverOn2xxBeforeCommit(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
	}}
	chain := makeChain(engine)

	var bodies []*closeTrackingBody
	sendCount := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sendCount++
		tb := &closeTrackingBody{Reader: strings.NewReader(`{"ok":true}`)}
		bodies = append(bodies, tb)
		return UpstreamOutcome{Resp: &http.Response{
			StatusCode: 200, Body: tb, Header: make(http.Header),
		}}
	}

	handleCount := 0
	result := chain.Execute(context.Background(), execOpts(
		func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			handleCount++
			if handleCount == 1 {
				// stream.go, first-byte timeout: nenhum byte chegou ao cliente.
				return false, errors.New("stream first-byte timeout")
			}
			return true, nil
		},
	), send)

	if result.Err != nil {
		t.Fatalf("err: %v (deveria ter feito failover para a chave 2)", result.Err)
	}
	if !result.Committed {
		t.Error("Committed = false, want true (resposta da 2ª chave entregue)")
	}
	if sendCount != 2 || handleCount != 2 {
		t.Errorf("send = %d, handle = %d; want 2, 2", sendCount, handleCount)
	}
	if result.Attempts != 2 {
		t.Errorf("attempts = %d, want 2", result.Attempts)
	}
	if len(result.TriedKeyIDs) != 1 || result.TriedKeyIDs[0] != 1 {
		t.Errorf("TriedKeyIDs = %v, want [1]", result.TriedKeyIDs)
	}
	if len(engine.failedKeys) != 1 {
		t.Fatalf("failedKeys = %v, want exatamente a chave 1", engine.failedKeys)
	}
	fk := engine.failedKeys[0]
	if fk.KeyID != 1 || fk.StatusCode != 0 || fk.BodyLen == 0 {
		t.Errorf("failedKeys[0] = %+v, want {KeyID:1 StatusCode:0 BodyLen:>0}", fk)
	}
	if engine.succeededKey != 2 {
		t.Errorf("succeededKey = %v, want 2", engine.succeededKey)
	}
	// A segunda resolução excluiu a chave que falhou.
	if len(engine.triedKeys) != 1 || engine.triedKeys[0] != 1 {
		t.Errorf("exclude na 2ª resolução = %v, want [1]", engine.triedKeys)
	}
	// Nenhum body vazado (conexões ao upstream são fechadas pelo chain).
	for i, b := range bodies {
		if !b.closed {
			t.Errorf("body da tentativa %d não foi fechado", i+1)
		}
	}
}

// TestFailoverChain_CommittedFailureIsTerminal (#43): 2xx que falha APÓS o
// primeiro byte ao cliente continua terminal — não há failover transparente,
// o cliente já tem parte da resposta — e penaliza a chave: com o contexto
// vivo, quem quebrou foi o provedor.
func TestFailoverChain_CommittedFailureIsTerminal(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2), // nunca deveria ser usada
	}}
	chain := makeChain(engine)

	sendCount := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sendCount++
		return okOutcome()
	}

	boom := errors.New("copy body: broken pipe")
	result := chain.Execute(context.Background(), execOpts(
		func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, boom
		},
	), send)

	if sendCount != 1 {
		t.Errorf("send = %d, want 1 (terminal após commit)", sendCount)
	}
	if engine.resolveIdx != 1 {
		t.Errorf("resolveIdx = %d, want 1 (nenhuma segunda resolução)", engine.resolveIdx)
	}
	if !result.Committed {
		t.Error("Committed = false, want true")
	}
	if !errors.Is(result.Err, boom) {
		t.Errorf("err = %v, want wrap de %v", result.Err, boom)
	}
	if len(engine.failedKeys) != 1 || engine.failedKeys[0].KeyID != 1 {
		t.Errorf("failedKeys = %v, want exatamente a chave 1 (falha do provedor penaliza)", engine.failedKeys)
	}
	if engine.succeededKey != 0 {
		t.Errorf("OnKeySucceeded não deve ser chamado; got key %v", engine.succeededKey)
	}
}

// TestFailoverChain_CancelledContextBeforeExecuteSendsNothing (#43): contexto
// já cancelado/expirado ANTES do Execute → zero resoluções e zero envios; só
// devolve o erro do contexto (sem wrap), sem penalizar ninguém.
func TestFailoverChain_CancelledContextBeforeExecuteSendsNothing(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "cancelado",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "expirado",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
				makeKeyResolution(1),
				makeKeyResolution(2),
			}}
			chain := makeChain(engine)

			ctx, cancel := tc.ctx()
			defer cancel()

			sendCount := 0
			send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
				sendCount++
				return okOutcome()
			}

			result := chain.Execute(ctx, execOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
				t.Error("HandleResponse não deve ser chamada")
				return false, nil
			}), send)

			if sendCount != 0 {
				t.Errorf("send = %d, want 0", sendCount)
			}
			if engine.resolveIdx != 0 {
				t.Errorf("resolveIdx = %d, want 0 (nenhuma resolução)", engine.resolveIdx)
			}
			if result.Attempts != 0 || len(result.TriedKeyIDs) != 0 {
				t.Errorf("attempts = %d, tried = %v; want 0, []", result.Attempts, result.TriedKeyIDs)
			}
			if result.Err != tc.wantErr {
				t.Errorf("err = %#v, want exatamente %v (sem wrap)", result.Err, tc.wantErr)
			}
			if len(engine.failedKeys) != 0 {
				t.Errorf("OnKeyFailed não deve ser chamado; failedKeys = %v", engine.failedKeys)
			}
		})
	}
}
