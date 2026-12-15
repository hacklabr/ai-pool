package routing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	// concurrencyRefused registra as chamadas a OnKeyConcurrencyRefusal
	// (issue #66) — o caminho que NÃO passa por OnKeyFailed.
	concurrencyRefused []failedKeyInfo
	// sticky, quando definido, é devolvido em TODA resolução — a afinidade
	// que volta à mesma chave a cada re-resolução (#67); a fila é ignorada.
	sticky *domain.KeyResolution
	// slots/hold: com slots != nil, OnKeyConcurrencyRefused marca a ocupação
	// da chave como o engine real faz (#67) — nível = em-voo depois da
	// liberação da recusada, hold = intervalo da sondagem.
	slots domain.SlotLimiter
	hold  time.Duration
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
	// Captura exclude (para validar que chain excluiu corretadamente).
	m.triedKeys = append([]domain.ID{}, exclude...)

	// Afinidade que volta à mesma chave (#67): ignora a fila e o exclude.
	if m.sticky != nil {
		return m.sticky, nil
	}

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

func (m *mockRoutingEngine) OnKeyConcurrencyRefused(_ context.Context, _ domain.OrganizationID, keyID domain.ID, providerID domain.ID, _ string, statusCode int, body []byte) error {
	m.mu.Lock()
	m.concurrencyRefused = append(m.concurrencyRefused, failedKeyInfo{
		KeyID: keyID, StatusCode: statusCode, BodyLen: len(body),
	})
	slots, hold := m.slots, m.hold
	m.mu.Unlock()
	// Como o engine real: marca a ocupação (o chain já liberou a recusada).
	if slots != nil && hold > 0 {
		slots.MarkSaturated(keyID, providerID, slots.Inflight(keyID), statusCode, body, hold)
	}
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

// =============================================================================
// Recusa de concorrência (issue #66, RF-20) — nunca é erro da chave.
// =============================================================================

// refusalOutcome é uma resposta de erro do provedor com o corpo dado.
func refusalOutcome(statusCode int, body string) UpstreamOutcome {
	return UpstreamOutcome{Resp: &http.Response{
		StatusCode: statusCode,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}}
}

// keyTaggedExecOpts é execOpts com um header que identifica a chave da
// tentativa — o send falso decide a resposta por ele.
func keyTaggedExecOpts(handle func(ctx context.Context, resp *http.Response, res *domain.KeyResolution) (bool, error)) ExecuteOptions {
	opts := execOpts(handle)
	opts.BuildRequest = func(_ context.Context, res *domain.KeyResolution) (*http.Request, error) {
		req := httptest.NewRequest("POST", "/v1/x", nil)
		req.Header.Set("X-Test-Key-ID", strconv.FormatInt(int64(res.Key.ID), 10))
		return req, nil
	}
	return opts
}

// refuseKeyThenOK devolve um send que recusa a chave dada com o status/corpo
// dados e responde 200 a qualquer outra.
func refuseKeyThenOK(refusedKeyID domain.ID, statusCode int, body string) SendUpstreamFunc {
	tag := strconv.FormatInt(int64(refusedKeyID), 10)
	return func(_ context.Context, req *http.Request) UpstreamOutcome {
		if req.Header.Get("X-Test-Key-ID") == tag {
			return refusalOutcome(statusCode, body)
		}
		return okOutcome()
	}
}

// TestFailoverChain_ConcurrencyRefusalDoesNotPenalizeKey (#66, RF-20): a
// recusa identificada pelo detector (corpos reais do Kimi em 403 e 429, da
// Z.ai em 429) vai por OnKeyConcurrencyRefused — nunca por OnKeyFailed — e a
// requisição segue pela próxima chave com a mecânica de hoje: chave recusada
// excluída desta requisição, backoff, segunda tentativa.
func TestFailoverChain_ConcurrencyRefusalDoesNotPenalizeKey(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
	}{
		{"Kimi 403 da produção", "kimi", 403, kimiConcurrencyBody},
		{"Kimi 429 da doc oficial", "kimi", 429, kimiConcurrencyBody},
		{"Z.ai 429 código 1302", "zai", 429, zaiConcurrency429},
		{"Z.ai 429 código 3009", "z-ai", 429, zai3009Body},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := makeKeyResolution(1)
			first.Provider.Slug = tc.slug
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{first, makeKeyResolution(2)}}
			chain := makeChain(engine)

			sendCount := 0
			send := func(ctx context.Context, req *http.Request) UpstreamOutcome {
				sendCount++
				return refuseKeyThenOK(1, tc.statusCode, tc.body)(ctx, req)
			}

			result := chain.Execute(context.Background(), keyTaggedExecOpts(
				func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
					return true, nil
				},
			), send)

			if result.Err != nil {
				t.Fatalf("err: %v (deveria ter seguido pela chave 2)", result.Err)
			}
			if !result.Committed {
				t.Error("Committed = false, want true (resposta da 2ª chave entregue)")
			}
			if sendCount != 2 || result.Attempts != 2 {
				t.Errorf("send = %d, attempts = %d; want 2, 2", sendCount, result.Attempts)
			}
			if len(result.TriedKeyIDs) != 1 || result.TriedKeyIDs[0] != 1 {
				t.Errorf("TriedKeyIDs = %v, want [1] (chave recusada sai desta requisição)", result.TriedKeyIDs)
			}
			if len(engine.failedKeys) != 0 {
				t.Errorf("OnKeyFailed não deve ser chamado por recusa de concorrência; failedKeys = %v", engine.failedKeys)
			}
			if len(engine.concurrencyRefused) != 1 {
				t.Fatalf("OnKeyConcurrencyRefused = %v, want exatamente uma chamada", engine.concurrencyRefused)
			}
			got := engine.concurrencyRefused[0]
			if got.KeyID != 1 || got.StatusCode != tc.statusCode || got.BodyLen != len(tc.body) {
				t.Errorf("OnKeyConcurrencyRefused = %+v, want {KeyID:1 StatusCode:%d BodyLen:%d}", got, tc.statusCode, len(tc.body))
			}
			if engine.succeededKey != 2 {
				t.Errorf("OnKeySucceeded = chave %v, want 2", engine.succeededKey)
			}
			// A segunda resolução excluiu a chave recusada — como hoje. Que a
			// exclusão vale só para ESTA requisição (não para as outras) é
			// provado com o engine real em TestEngine_CooldownSkipsKeyForNewSession
			// e TestFailoverChain_FiveConcurrencyRefusalsNeverAutoDisable.
			if len(engine.triedKeys) != 1 || engine.triedKeys[0] != 1 {
				t.Errorf("exclude na 2ª resolução = %v, want [1]", engine.triedKeys)
			}
		})
	}
}

// TestFailoverChain_OtherRefusalsStillPenalize (#66): tudo o que NÃO é
// recusa de concorrência segue o caminho de hoje — OnKeyFailed com status e
// corpo, nunca OnKeyConcurrencyRefused. Inclui os negativos do detector: 429
// de cota, 403 de plano, 1305 da Z.ai, e texto de concorrência em status que
// não é 403/429.
func TestFailoverChain_OtherRefusalsStillPenalize(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
	}{
		{"401 auth", "kimi", 401, `{"error":{"message":"invalid api key"}}`},
		{"403 de plano (does not have access)", "kimi", 403, kimiPlan403Body},
		{"429 de cota (usage limit for this period)", "kimi", 429, kimiQuota429Body},
		{"429 Z.ai 1305 (capacidade do modelo)", "zai", 429, zai1305Body},
		{"403 Z.ai 1302 (código só vale em 429)", "zai", 403, `{"error":{"code":"1302"}}`},
		{"500 com texto de concorrência (status decide)", "kimi", 500, `concurrent request limit`},
		{"erro de rede (sem status)", "kimi", 0, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := makeKeyResolution(1)
			first.Provider.Slug = tc.slug
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{first, makeKeyResolution(2)}}
			chain := makeChain(engine)

			sendCount := 0
			send := func(ctx context.Context, req *http.Request) UpstreamOutcome {
				sendCount++
				if req.Header.Get("X-Test-Key-ID") == "1" && tc.statusCode == 0 {
					return UpstreamOutcome{Err: errors.New("connection reset")}
				}
				return refuseKeyThenOK(1, tc.statusCode, tc.body)(ctx, req)
			}

			result := chain.Execute(context.Background(), keyTaggedExecOpts(
				func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
					return true, nil
				},
			), send)

			if result.Err != nil || engine.succeededKey != 2 {
				t.Fatalf("err = %v, succeeded = %v; want nil e chave 2", result.Err, engine.succeededKey)
			}
			if sendCount != 2 {
				t.Errorf("send = %d, want 2", sendCount)
			}
			if len(engine.concurrencyRefused) != 0 {
				t.Errorf("OnKeyConcurrencyRefused não deveria ser chamado; got %v", engine.concurrencyRefused)
			}
			if len(engine.failedKeys) != 1 {
				t.Fatalf("OnKeyFailed = %v, want exatamente a chave 1", engine.failedKeys)
			}
			fk := engine.failedKeys[0]
			if fk.KeyID != 1 || fk.StatusCode != tc.statusCode {
				t.Errorf("OnKeyFailed = %+v, want {KeyID:1 StatusCode:%d}", fk, tc.statusCode)
			}
		})
	}
}

// TestFailoverChain_StreamFailureWithConcurrencyTextStillPenalizes (#66):
// 2xx que falha antes do commit com erro de stream cujo TEXTO cita
// "concurrent request limit" chega com statusCode 0 — o detector devolve
// false e a chave é penalizada como hoje (#43). Só um 403/429 do provedor
// com corpo de concorrência escapa da penalização.
func TestFailoverChain_StreamFailureWithConcurrencyTextStillPenalizes(t *testing.T) {
	engine := &mockRoutingEngine{queue: []*domain.KeyResolution{
		makeKeyResolution(1),
		makeKeyResolution(2),
	}}
	chain := makeChain(engine)

	handleCount := 0
	result := chain.Execute(context.Background(), execOpts(
		func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			handleCount++
			if handleCount == 1 {
				return false, errors.New("stream first-byte timeout; upstream said: concurrent request limit")
			}
			return true, nil
		},
	), func(_ context.Context, _ *http.Request) UpstreamOutcome { return okOutcome() })

	if result.Err != nil || engine.succeededKey != 2 {
		t.Fatalf("err = %v, succeeded = %v; want nil e chave 2", result.Err, engine.succeededKey)
	}
	if len(engine.concurrencyRefused) != 0 {
		t.Errorf("OnKeyConcurrencyRefused não deveria ser chamado com status 0; got %v", engine.concurrencyRefused)
	}
	if len(engine.failedKeys) != 1 || engine.failedKeys[0].KeyID != 1 || engine.failedKeys[0].StatusCode != 0 {
		t.Errorf("OnKeyFailed = %v, want exatamente a chave 1 com status 0", engine.failedKeys)
	}
}

// countAuditEvents conta os eventos de auditoria com a ação dada.
func countAuditEvents(f *fakeAuditor, action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.events {
		if a == action {
			n++
		}
	}
	return n
}

// TestFailoverChain_FiveConcurrencyRefusalsNeverAutoDisable (#66, RF-20 —
// critério de aceite): chave que recebe CINCO recusas de limite simultâneo em
// dois minutos continua no pool. RoutingEngine e AutoDisableManager REAIS
// atrás do chain (o KeyRepoPort falso conta a transição); a conversa está
// pinada na chave 1 pela afinidade — o caso de produção: a mesma conversa
// bate no limite repetidamente, cada requisição segue pela chave 2 e nada
// conta como erro da chave. A contraprova (429 de cota) prova que o caminho
// de penalização segue intacto: cinco erros de cota desativam a chave.
func TestFailoverChain_FiveConcurrencyRefusalsNeverAutoDisable(t *testing.T) {
	cases := []struct {
		name            string
		statusCode      int
		body            string
		wantTransitions int
		wantCooldown    bool
	}{
		{"Kimi 403 da produção", 403, kimiConcurrencyBody, 0, true},
		{"Kimi 429 da doc oficial", 429, kimiConcurrencyBody, 0, true},
		{"Z.ai 429 código 1302", 429, zaiConcurrency429, 0, true},
		{"contraprova: 429 de cota desativa como hoje", 429, kimiQuota429Body, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t, 1, 2)
			f.deps.provider.Slug = "kimi"
			autoDisable, repo, _ := newAutoDisableManagerForTest(t, f.now)
			auditor := &fakeAuditor{}
			autoDisable.SetTransitionAuditor(auditor)
			engine := NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, autoDisable, discardLogger(),
				WithEngineClock(func() time.Time { return f.now }),
				WithConcurrencyCooldown(5*time.Second),
			)
			engine.SetTransitionAuditor(auditor)
			chain := makeChain(engine)

			send := refuseKeyThenOK(1, tc.statusCode, tc.body)
			opts := keyTaggedExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
				return true, nil
			})
			opts.OrgID, opts.UserID, opts.Model, opts.ConversationKey = engineTestOrgID, engineTestUser, engineTestModel, convKey

			// Cinco recusas em dois minutos (10 s entre cada — cada uma fora
			// do resfriamento de 5 s da anterior, como numa rajada real).
			for i := 0; i < 5; i++ {
				f.now = f.now.Add(10 * time.Second)
				// A conversa está pinada na chave 1 (a afinidade vence o
				// resfriamento — #66, ADR-0020).
				if err := f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3); err != nil {
					t.Fatalf("Remember: %v", err)
				}
				res := chain.Execute(context.Background(), opts, send)
				if res.Err != nil {
					t.Fatalf("execução %d: err = %v (deveria seguir pela chave 2)", i+1, res.Err)
				}
				if res.Attempts != 2 || len(res.TriedKeyIDs) != 1 || res.TriedKeyIDs[0] != 1 {
					t.Fatalf("execução %d: attempts = %d tried = %v, want 2 e [1]", i+1, res.Attempts, res.TriedKeyIDs)
				}
			}

			if repo.transitions != tc.wantTransitions {
				t.Errorf("TransitionToAutoDisabled chamado %d vez(es), want %d", repo.transitions, tc.wantTransitions)
			}
			if got := countAuditEvents(auditor, AuditActionAutoDisable); got != tc.wantTransitions {
				t.Errorf("eventos %s = %d, want %d", AuditActionAutoDisable, got, tc.wantTransitions)
			}
			if got := countAuditEvents(auditor, AuditActionCooldown); (got > 0) != tc.wantCooldown {
				t.Errorf("eventos %s = %d, want %v", AuditActionCooldown, got, map[bool]string{true: "≥ 1", false: "0"}[tc.wantCooldown])
			}

			// Expirado o último resfriamento, a chave 1 volta a ser candidata
			// para sessão nova — não ficou excluída para as outras requisições.
			f.now = f.now.Add(10 * time.Second)
			res, err := engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
				engineTestModel, "", []domain.ID{2})
			if err != nil || res == nil || res.Key.ID != 1 {
				t.Errorf("sessão nova com a chave 2 excluída = (%v, %v), want chave 1 de volta", res, err)
			}
		})
	}
}

// =============================================================================
// Fila de espera por vaga (issue #67, RF-21, ADR-0020).
//
// A recusa de concorrência com a fila ligada NÃO migra: a afinidade espera a
// vaga na própria chave (sondagem a cada hold até o provedor aceitar), a
// sessão nova vai para outra chave não-ocupada sem esperar, e com todas
// ocupadas espera na fila do provedor. Ao estourar o teto, o cliente recebe a
// recusa ORIGINAL do provedor. A vaga (release) volta em toda saída — o
// em-voo termina em zero em todos os caminhos.
// =============================================================================

// makeWaitingChain é makeChain com a fila de espera ligada (ou não) sobre o
// KeySlots dado.
func makeWaitingChain(engine domain.RoutingEngine, slots domain.SlotLimiter, enabled bool, waitCap, hold time.Duration) *FailoverChain {
	return NewFailoverChain(engine, BackoffConfig{Base: time.Millisecond, Cap: 5 * time.Millisecond}, discardLogger(),
		WithKeyWait(KeyWaitConfig{Slots: slots, Enabled: enabled, WaitCap: waitCap, Hold: hold}),
	)
}

// stickyAffinity devolve uma resolução de afinidade para a chave 1 no provedor
// kimi, para o motor falso devolver a cada re-resolução.
func stickyAffinity() *domain.KeyResolution {
	res := makeKeyResolution(1)
	res.Provider.Slug = "kimi"
	res.ViaAffinity = true
	return res
}

// recordingHandle devolve um HandleResponse que repassa status + corpo para o
// recorder (como o proxy faz com uma resposta do provedor).
func recordingHandle(rec *httptest.ResponseRecorder) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
	return func(_ context.Context, resp *http.Response, _ *domain.KeyResolution) (bool, error) {
		b, _ := io.ReadAll(resp.Body)
		rec.WriteHeader(resp.StatusCode)
		_, _ = rec.Write(b)
		return true, nil
	}
}

// tagOf devolve a chave da tentativa (header X-Test-Key-ID do request).
func tagOf(req *http.Request) string { return req.Header.Get("X-Test-Key-ID") }

// engineExecOpts é keyTaggedExecOpts com a org/o usuário/o modelo do motor
// real (engineFixture) — o deps falso só conhece engineTestModel.
func engineExecOpts(handle func(ctx context.Context, resp *http.Response, res *domain.KeyResolution) (bool, error)) ExecuteOptions {
	opts := keyTaggedExecOpts(handle)
	opts.OrgID, opts.UserID, opts.Model = engineTestOrgID, engineTestUser, engineTestModel
	return opts
}

// TestFailoverChain_AffinityWaitsForSlotOnSameKey (critério de aceite): 429
// de concorrência na chave de afinidade → o chain marca a ocupação e, na
// re-resolução, a afinidade volta à MESMA chave e espera nela; a sondagem
// (hold) despacha de novo e o provedor aceita → 200 na mesma chave. Uma só
// chave tentada, nenhum OnKeyFailed, nenhum triedKeys, em-voo zero no fim.
func TestFailoverChain_AffinityWaitsForSlotOnSameKey(t *testing.T) {
	slots := NewKeySlots()
	engine := &mockRoutingEngine{sticky: stickyAffinity(), slots: slots, hold: 40 * time.Millisecond}
	chain := makeWaitingChain(engine, slots, true, 2*time.Second, 40*time.Millisecond)

	var tags []string
	send := func(_ context.Context, req *http.Request) UpstreamOutcome {
		tags = append(tags, tagOf(req))
		if len(tags) == 1 {
			return refusalOutcome(429, kimiConcurrencyBody)
		}
		return okOutcome()
	}
	start := time.Now()
	result := chain.Execute(context.Background(), keyTaggedExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
		return true, nil
	}), send)

	if result.Err != nil || !result.Committed {
		t.Fatalf("result = %+v, want sucesso commitado", result)
	}
	if len(tags) != 2 || tags[0] != "1" || tags[1] != "1" {
		t.Errorf("tentativas = %v, want [1 1] (a mesma chave, duas vezes)", tags)
	}
	if waited := time.Since(start); waited < 30*time.Millisecond {
		t.Errorf("total = %v, want ≥ hold (a segunda tentativa esperou a vaga)", waited)
	}
	if len(engine.failedKeys) != 0 {
		t.Errorf("OnKeyFailed não deve ser chamado por recusa de concorrência; failedKeys = %v", engine.failedKeys)
	}
	if len(engine.concurrencyRefused) != 1 || engine.concurrencyRefused[0].KeyID != 1 {
		t.Errorf("OnKeyConcurrencyRefused = %v, want exatamente a chave 1", engine.concurrencyRefused)
	}
	if len(result.TriedKeyIDs) != 0 || len(engine.triedKeys) != 0 {
		t.Errorf("nenhuma chave excluída nesta requisição: TriedKeyIDs = %v exclude = %v", result.TriedKeyIDs, engine.triedKeys)
	}
	if engine.succeededKey != 1 {
		t.Errorf("OnKeySucceeded = chave %v, want 1", engine.succeededKey)
	}
	if n := slots.Inflight(1); n != 0 {
		t.Errorf("Inflight final = %d, want 0 (release após o sucesso)", n)
	}
	if slots.IsSaturated(1) {
		t.Error("ocupação deveria ter terminado com o 200")
	}
}

// TestFailoverChain_NewSessionSkipsSaturatedKeyWithoutWaiting (critério de
// aceite): sessão nova com UMA chave ocupada vai para a outra sem esperar —
// nada entra na fila, nenhuma sondagem, à primeira.
func TestFailoverChain_NewSessionSkipsSaturatedKeyWithoutWaiting(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots()
	const hold = time.Hour // sem expiração: só a escolha certa evita esperar
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(hold),
		WithSlotLimiter(slots),
	)
	f.refuseKey(t, 1, 403, kimiConcurrencyBody) // level 0, hold = 1h
	chain := makeWaitingChain(f.engine, slots, true, 2*time.Second, hold)

	var tags []string
	result := chain.Execute(context.Background(), engineExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
		return true, nil
	}), func(_ context.Context, req *http.Request) UpstreamOutcome {
		tags = append(tags, tagOf(req))
		return okOutcome()
	})

	if result.Err != nil || len(tags) != 1 || tags[0] != "2" {
		t.Fatalf("result = %+v tentativas = %v, want sucesso na chave 2 à primeira", result, tags)
	}
	if n := slots.Waiters(1) + slots.Waiters(2); n != 0 {
		t.Errorf("ninguém deveria esperar: waiters = %d", n)
	}
	if n := slots.Inflight(1) + slots.Inflight(2); n != 0 {
		t.Errorf("Inflight final = %d, want 0", n)
	}
}

// TestFailoverChain_AllSaturatedWaitsInProviderQueue (critério de aceite):
// sessão nova com TODAS ocupadas espera na fila "qualquer chave" — nada é
// despachado antes de um sinal; quando a ocupação expira (sondagem do
// provedor), a re-resolução escolhe uma chave e atende.
func TestFailoverChain_AllSaturatedWaitsInProviderQueue(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots()
	const hold = 120 * time.Millisecond
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(hold),
		WithSlotLimiter(slots),
	)
	f.refuseKey(t, 1, 429, zaiConcurrency429)
	f.refuseKey(t, 2, 429, zaiConcurrency429)
	chain := makeWaitingChain(f.engine, slots, true, 2*time.Second, hold)

	var sends atomic.Int32
	result := chain.Execute(context.Background(), engineExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
		return true, nil
	}), func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sends.Add(1)
		return okOutcome()
	})

	if result.Err != nil || !result.Committed {
		t.Fatalf("result = %+v, want sucesso após a espera na fila do provedor", result)
	}
	if got := sends.Load(); got != 1 {
		t.Errorf("tentativas = %d, want 1 (só depois da vaga)", got)
	}
	if n := slots.Inflight(1) + slots.Inflight(2); n != 0 {
		t.Errorf("Inflight final = %d, want 0", n)
	}
}

// TestFailoverChain_AllSaturatedDispatchesNothingBeforeSignal: a prova de
// concorrência do critério — enquanto todas estão ocupadas (hold longo), o
// chain não despacha nada; a execução só termina com a fila.
func TestFailoverChain_AllSaturatedDispatchesNothingBeforeSignal(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots()
	const hold = time.Hour
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(hold),
		WithSlotLimiter(slots),
	)
	// Uma requisição nossa em curso na chave 1 quando ela é recusada: o
	// nível da ocupação é 1 e só a liberação dela abre a vaga (hold = 1h).
	release1, _, _ := slots.Acquire(context.Background(), 1, engineTestProviderID, 0)
	f.refuseKey(t, 1, 429, zaiConcurrency429)
	f.refuseKey(t, 2, 429, zaiConcurrency429)
	chain := makeWaitingChain(f.engine, slots, true, time.Hour, hold)

	var sends atomic.Int32
	done := make(chan FailoverResult, 1)
	go func() {
		done <- chain.Execute(context.Background(), engineExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
			return true, nil
		}), func(_ context.Context, _ *http.Request) UpstreamOutcome {
			sends.Add(1)
			return okOutcome()
		})
	}()

	select {
	case r := <-done:
		t.Fatalf("terminou sem sinal de vaga: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if got := sends.Load(); got != 0 {
		t.Fatalf("despachou %d requisição(ões) com todas ocupadas, want 0", got)
	}
	// A vaga abre: a liberação abaixo do level termina a ocupação da chave 1,
	// a fila do provedor acorda e a re-resolução escolhe a chave aberta.
	release1()
	select {
	case r := <-done:
		if r.Err != nil {
			t.Fatalf("err = %v após a vaga", r.Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("não atendeu depois da vaga aberta")
	}
	if got := sends.Load(); got != 1 {
		t.Errorf("tentativas = %d, want 1", got)
	}
}

// TestFailoverChain_WaitCapRelaysOriginalRefusal (critério de aceite):
// estourado o teto com a chave ainda recusando, o cliente recebe o status e
// o corpo ORIGINAIS do 429 do provedor — pelo mesmo callback que repassa a
// resposta dele — com Committed = true e sem penalizar ninguém.
func TestFailoverChain_WaitCapRelaysOriginalRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
	}{
		{"Kimi 429 da doc oficial", 429, kimiConcurrencyBody},
		{"Kimi 403 da produção", 403, kimiConcurrencyBody},
		{"Z.ai 429 código 1302", 429, zaiConcurrency429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := NewKeySlots()
			engine := &mockRoutingEngine{sticky: stickyAffinity(), slots: slots, hold: 20 * time.Millisecond}
			chain := makeWaitingChain(engine, slots, true, 90*time.Millisecond, 20*time.Millisecond)

			sends := 0
			send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
				sends++
				return refusalOutcome(tc.statusCode, tc.body)
			}
			rec := httptest.NewRecorder()
			start := time.Now()
			result := chain.Execute(context.Background(), keyTaggedExecOpts(recordingHandle(rec)), send)
			elapsed := time.Since(start)

			if result.Err != nil {
				t.Fatalf("err = %v, want nil (a recusa foi repassada, não é erro do pool)", result.Err)
			}
			if !result.Committed {
				t.Error("Committed = false, want true (o cliente recebeu a recusa)")
			}
			if rec.Code != tc.statusCode || rec.Body.String() != tc.body {
				t.Errorf("cliente recebeu %d %q, want o ORIGINAL %d %q", rec.Code, rec.Body.String(), tc.statusCode, tc.body)
			}
			if elapsed < 80*time.Millisecond || elapsed > 2*time.Second {
				t.Errorf("total = %v, want ≈ teto (90ms)", elapsed)
			}
			if sends < 2 {
				t.Errorf("tentativas = %d, want ≥ 2 (sondagens antes do teto)", sends)
			}
			if len(engine.failedKeys) != 0 {
				t.Errorf("OnKeyFailed não deve ser chamado; failedKeys = %v", engine.failedKeys)
			}
			if engine.succeededKey != 0 {
				t.Errorf("OnKeySucceeded não deve ser chamado; got chave %v", engine.succeededKey)
			}
			if n := slots.Inflight(1); n != 0 {
				t.Errorf("Inflight final = %d, want 0", n)
			}
			if n := slots.Waiters(1); n != 0 {
				t.Errorf("Waiters final = %d, want 0", n)
			}
		})
	}
}

// TestFailoverChain_WaitCapIsPerRequest: o teto é por REQUEST — as sondagens
// recusadas voltam à fila sem renovar o teto; o total fica ≈ teto, não
// teto × número de esperas.
func TestFailoverChain_WaitCapIsPerRequest(t *testing.T) {
	slots := NewKeySlots()
	engine := &mockRoutingEngine{sticky: stickyAffinity(), slots: slots, hold: 15 * time.Millisecond}
	chain := makeWaitingChain(engine, slots, true, 80*time.Millisecond, 15*time.Millisecond)

	sends := 0
	send := func(_ context.Context, _ *http.Request) UpstreamOutcome {
		sends++
		return refusalOutcome(429, kimiConcurrencyBody)
	}
	rec := httptest.NewRecorder()
	start := time.Now()
	result := chain.Execute(context.Background(), keyTaggedExecOpts(recordingHandle(rec)), send)
	elapsed := time.Since(start)

	if result.Err != nil || rec.Code != 429 {
		t.Fatalf("result = %+v rec = %d, want recusa 429 repassada", result, rec.Code)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("total = %v, want ≈ teto (80ms) — o teto não pode renovar a cada espera", elapsed)
	}
	if sends > 8 {
		t.Errorf("tentativas = %d, want ≤ 8 (uma sondagem por hold até o teto)", sends)
	}
}

// TestFailoverChain_PerKeyWaitCapWins: o teto cadastrado na chave vence o do
// chain (cópia em KeyResolution.ConcurrencyWaitCap — sem DB no chain).
func TestFailoverChain_PerKeyWaitCapWins(t *testing.T) {
	slots := NewKeySlots()
	res := stickyAffinity()
	keyCap := 60 * time.Millisecond
	res.ConcurrencyWaitCap = &keyCap
	engine := &mockRoutingEngine{sticky: res, slots: slots, hold: time.Hour} // sem sondagem
	chain := makeWaitingChain(engine, slots, true, 5*time.Second, time.Hour) // chain: 5s

	rec := httptest.NewRecorder()
	start := time.Now()
	result := chain.Execute(context.Background(), keyTaggedExecOpts(recordingHandle(rec)),
		func(_ context.Context, _ *http.Request) UpstreamOutcome {
			return refusalOutcome(429, kimiConcurrencyBody)
		})
	elapsed := time.Since(start)
	if result.Err != nil || rec.Code != 429 {
		t.Fatalf("result = %+v rec = %d, want recusa 429 repassada", result, rec.Code)
	}
	if elapsed < 50*time.Millisecond || elapsed > time.Second {
		t.Errorf("total = %v, want ≈ teto da chave (60ms), não o do chain (5s)", elapsed)
	}
}

// TestFailoverChain_KeyWaitDisabledKeepsFailover (critério de aceite): com a
// fila desligada (interruptor, ou hold zero — sem sondagem possível), a
// recusa segue o caminho da #66: marca, exclui, backoff, próxima chave.
func TestFailoverChain_KeyWaitDisabledKeepsFailover(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		hold    time.Duration
	}{
		{"interruptor desligado", false, 5 * time.Second},
		{"hold zero (resfriamento desligado)", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := NewKeySlots()
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{makeKeyResolution(1), makeKeyResolution(2)}, slots: slots, hold: tc.hold}
			chain := makeWaitingChain(engine, slots, tc.enabled, 2*time.Second, tc.hold)

			sendCount := 0
			result := chain.Execute(context.Background(), keyTaggedExecOpts(func(_ context.Context, _ *http.Response, _ *domain.KeyResolution) (bool, error) {
				return true, nil
			}), func(ctx context.Context, req *http.Request) UpstreamOutcome {
				sendCount++
				return refuseKeyThenOK(1, 429, kimiConcurrencyBody)(ctx, req)
			})

			if result.Err != nil || engine.succeededKey != 2 {
				t.Fatalf("err = %v succeeded = %v; want nil e chave 2", result.Err, engine.succeededKey)
			}
			if sendCount != 2 || len(result.TriedKeyIDs) != 1 || result.TriedKeyIDs[0] != 1 {
				t.Errorf("tentativas = %d tried = %v, want 2 e [1] (failover da #66)", sendCount, result.TriedKeyIDs)
			}
			if len(engine.failedKeys) != 0 || len(engine.concurrencyRefused) != 1 {
				t.Errorf("failedKeys = %v refused = %v, want nenhum e um (não penaliza)", engine.failedKeys, engine.concurrencyRefused)
			}
		})
	}
}

// TestFailoverChain_SlotReleasedOnEveryExit (critério de aceite): o em-voo
// não vaza — release em toda saída da tentativa: sucesso, erro do cliente,
// erro recuperável penalizado, recusa de concorrência (fila), falha do
// stream antes e depois do commit (stream interrompido), cancelamento e erro
// ao montar o request. Em-voo termina em zero e ninguém fica na fila.
func TestFailoverChain_SlotReleasedOnEveryExit(t *testing.T) {
	concurrencyBody := func(status int) SendUpstreamFunc {
		return func(_ context.Context, _ *http.Request) UpstreamOutcome {
			return refusalOutcome(status, kimiConcurrencyBody)
		}
	}
	cases := []struct {
		name    string
		sticky  bool
		send    func(cancel context.CancelFunc) SendUpstreamFunc
		handle  func(t *testing.T, cancel context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error)
		build   func(error) func(context.Context, *domain.KeyResolution) (*http.Request, error)
		wantErr bool
	}{
		{
			name: "sucesso",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return okOutcome() }
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) { return true, nil }
			},
		},
		{
			name: "erro do cliente (400 repassado)",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome {
					return refusalOutcome(400, `{"error":"bad request"}`)
				}
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) { return true, nil }
			},
		},
		{
			name: "erro recuperável penalizado (500 → próxima chave)",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return refusalOutcome(500, "boom") }
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) { return true, nil }
			},
			wantErr: true, // esgota as chaves
		},
		{
			name:   "recusa de concorrência com a fila (teto → recusa repassada)",
			sticky: true,
			send:   func(context.CancelFunc) SendUpstreamFunc { return concurrencyBody(429) },
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) { return true, nil }
			},
		},
		{
			name: "stream interrompido antes do commit (first-byte timeout)",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return okOutcome() }
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
					return false, errors.New("stream first-byte timeout")
				}
			},
			wantErr: true,
		},
		{
			name: "stream interrompido depois do commit",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return okOutcome() }
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
					return true, errors.New("copy body: broken pipe")
				}
			},
			wantErr: true,
		},
		{
			name: "cancelamento durante o stream",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return okOutcome() }
			},
			handle: func(_ *testing.T, cancel context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
					cancel()
					return false, context.Canceled
				}
			},
			wantErr: true,
		},
		{
			name: "erro ao montar o request",
			send: func(context.CancelFunc) SendUpstreamFunc {
				return func(context.Context, *http.Request) UpstreamOutcome { return okOutcome() }
			},
			handle: func(*testing.T, context.CancelFunc) func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) {
				return func(context.Context, *http.Response, *domain.KeyResolution) (bool, error) { return true, nil }
			},
			build: func(err error) func(context.Context, *domain.KeyResolution) (*http.Request, error) {
				return func(context.Context, *domain.KeyResolution) (*http.Request, error) { return nil, err }
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slots := NewKeySlots()
			engine := &mockRoutingEngine{queue: []*domain.KeyResolution{makeKeyResolution(1), makeKeyResolution(2)}, slots: slots, hold: 20 * time.Millisecond}
			if tc.sticky {
				engine.sticky = stickyAffinity()
			}
			chain := makeWaitingChain(engine, slots, true, 60*time.Millisecond, 20*time.Millisecond)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opts := keyTaggedExecOpts(tc.handle(t, cancel))
			if tc.build != nil {
				opts.BuildRequest = tc.build(errors.New("bad body"))
			}
			result := chain.Execute(ctx, opts, tc.send(cancel))

			if (result.Err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr = %v", result.Err, tc.wantErr)
			}
			for _, id := range []domain.ID{1, 2} {
				if n := slots.Inflight(id); n != 0 {
					t.Errorf("Inflight(%d) = %d no fim, want 0 (release em toda saída)", id, n)
				}
				if n := slots.Waiters(id); n != 0 {
					t.Errorf("Waiters(%d) = %d no fim, want 0", id, n)
				}
			}
		})
	}
}
