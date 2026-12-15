package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// TestDecideTestAction_cobre os principais status codes do provedor e valida
// o mapeamento → ação de status da chave. É a função PURA central do KeyTester.
func TestDecideTestAction(t *testing.T) {
	cases := []struct {
		name            string
		slug            string
		statusCode      int
		header          http.Header
		body            []byte
		wantNewStatus   string
		wantReason      domain.KeyDisabledReason
		wantPersist     bool
		wantUntilNonNil bool // aplicável apenas quando newStatus == auto_disabled
	}{
		{
			name:            "200 OK reativa",
			slug:            "kimi",
			statusCode:      200,
			header:          http.Header{},
			body:            nil,
			wantNewStatus:   string(domain.KeyStatusEnabled),
			wantReason:      "",
			wantPersist:     true,
			wantUntilNonNil: false,
		},
		{
			name:            "401 auth_failed sem disabled_until",
			slug:            "kimi",
			statusCode:      401,
			header:          http.Header{},
			body:            []byte(`{"error":{"message":"invalid api key"}}`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonAuthFailed,
			wantPersist:     true,
			wantUntilNonNil: false,
		},
		{
			name:            "403 auth_failed sem disabled_until",
			slug:            "kimi",
			statusCode:      403,
			header:          http.Header{},
			body:            nil,
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonAuthFailed,
			wantPersist:     true,
			wantUntilNonNil: false,
		},
		{
			// Kimi Code responde 403 com "concurrent request limit" quando outra
			// request está em curso — transitório, não é falha de auth (issue #33).
			name:            "403 concurrent não persiste (#33)",
			slug:            "kimi",
			statusCode:      403,
			header:          http.Header{},
			body:            []byte(`{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again.","type":"access_terminated_error"}}`),
			wantNewStatus:   "",
			wantReason:      "",
			wantPersist:     false,
			wantUntilNonNil: false,
		},
		{
			// Kimi Code também responde 429 com o mesmo texto (doc oficial): a
			// regra da #33 passa a valer para 429 (issue #66) — antes virava
			// quota_exceeded + 1h.
			name:            "429 concurrent não persiste (#66)",
			slug:            "kimi",
			statusCode:      429,
			header:          http.Header{},
			body:            []byte(`{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again.","type":"rate_limit_error"}}`),
			wantNewStatus:   "",
			wantReason:      "",
			wantPersist:     false,
			wantUntilNonNil: false,
		},
		{
			name:            "429 Z.ai código 1302 (concorrência) não persiste (#66)",
			slug:            "zai",
			statusCode:      429,
			header:          http.Header{},
			body:            []byte(`{"error":{"code":"1302","msg":"Your account reached the concurrent request limit, please try again later."}}`),
			wantNewStatus:   "",
			wantReason:      "",
			wantPersist:     false,
			wantUntilNonNil: false,
		},
		{
			name:            "429 Z.ai código 1302 numérico, mesmo com Retry-After, não persiste (#66)",
			slug:            "z-ai",
			statusCode:      429,
			header:          http.Header{"Retry-After": []string{"3600"}},
			body:            []byte(`{"error":{"code":1302}}`),
			wantNewStatus:   "",
			wantReason:      "",
			wantPersist:     false,
			wantUntilNonNil: false,
		},
		{
			name:            "429 com Retry-After header (segundos)",
			slug:            "kimi",
			statusCode:      429,
			header:          http.Header{"Retry-After": []string{"3600"}},
			body:            nil,
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonQuotaExceeded,
			wantPersist:     true,
			wantUntilNonNil: true,
		},
		{
			name:            "429 sem Retry-After → fallback 1h",
			slug:            "kimi",
			statusCode:      429,
			header:          http.Header{},
			body:            []byte(`{"error":"quota exceeded"}`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonQuotaExceeded,
			wantPersist:     true,
			wantUntilNonNil: true,
		},
		{
			// 429 de cota (amostra real): segue quota_exceeded + data, como antes.
			name:            "429 de cota (usage limit for this period) → quota_exceeded",
			slug:            "kimi",
			statusCode:      429,
			header:          http.Header{},
			body:            []byte(`You've reached your usage limit for this period. Your quota will be refreshed in the next period.`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonQuotaExceeded,
			wantPersist:     true,
			wantUntilNonNil: true,
		},
		{
			// 1305 é falta de capacidade do modelo — não é concorrência da conta.
			name:            "429 Z.ai código 1305 (capacidade) → quota_exceeded, como antes",
			slug:            "zai",
			statusCode:      429,
			header:          http.Header{},
			body:            []byte(`{"error":{"code":"1305","msg":"The model is at capacity, please try again later."}}`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonQuotaExceeded,
			wantPersist:     true,
			wantUntilNonNil: true,
		},
		{
			// 403 de plano (amostra real) é auth — a regra de texto não casa.
			name:            "403 de plano (does not have access) → auth_failed",
			slug:            "moonshot",
			statusCode:      403,
			header:          http.Header{},
			body:            []byte(`Your current subscription does not have access to k3. Upgrade to an Moderato plan or above.`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonAuthFailed,
			wantPersist:     true,
			wantUntilNonNil: false,
		},
		{
			// O código da Z.ai só vale em 429: em 403 é auth/assinatura.
			name:            "403 Z.ai código 1302 → auth_failed",
			slug:            "zai",
			statusCode:      403,
			header:          http.Header{},
			body:            []byte(`{"error":{"code":"1302"}}`),
			wantNewStatus:   string(domain.KeyStatusAutoDisabled),
			wantReason:      domain.ReasonAuthFailed,
			wantPersist:     true,
			wantUntilNonNil: false,
		},
		{
			name:          "500 não persiste (infra do provedor)",
			slug:          "kimi",
			statusCode:    500,
			header:        http.Header{},
			body:          []byte(`{"error":"internal"}`),
			wantNewStatus: "",
			wantReason:    "",
			wantPersist:   false,
		},
		{
			name:          "502 não persiste",
			slug:          "kimi",
			statusCode:    502,
			header:        http.Header{},
			body:          nil,
			wantNewStatus: "",
			wantPersist:   false,
		},
		{
			name:          "503 não persiste",
			slug:          "kimi",
			statusCode:    503,
			header:        http.Header{},
			body:          nil,
			wantNewStatus: "",
			wantPersist:   false,
		},
		{
			name:          "400 bad request não persiste (erro do body, não da chave)",
			slug:          "kimi",
			statusCode:    400,
			header:        http.Header{},
			body:          []byte(`{"error":{"message":"invalid model"}}`),
			wantNewStatus: "",
			wantPersist:   false,
		},
		{
			name:          "404 não persiste",
			slug:          "kimi",
			statusCode:    404,
			header:        http.Header{},
			body:          nil,
			wantNewStatus: "",
			wantPersist:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newStatus, reason, until, persist := decideTestAction(tc.slug, tc.statusCode, tc.header, tc.body, nil)
			if newStatus != tc.wantNewStatus {
				t.Errorf("newStatus = %q, want %q", newStatus, tc.wantNewStatus)
			}
			if reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", reason, tc.wantReason)
			}
			if persist != tc.wantPersist {
				t.Errorf("persist = %v, want %v", persist, tc.wantPersist)
			}
			if tc.wantUntilNonNil && until == nil {
				t.Errorf("expected disabled_until non-nil, got nil")
			}
			if !tc.wantUntilNonNil && until != nil {
				t.Errorf("expected disabled_until nil, got %v", *until)
			}
			// Para 429, disabled_until deve estar no futuro (1h mínimo).
			if tc.wantUntilNonNil && until != nil {
				if !until.After(time.Now()) {
					t.Errorf("disabled_until deve ser futuro, got %v", *until)
				}
			}
		})
	}
}

// TestParseRetryAfter valida a extração de Retry-After (header e body).
func TestParseRetryAfter(t *testing.T) {
	t.Run("header segundos", func(t *testing.T) {
		h := http.Header{"Retry-After": []string{"60"}}
		until := parseRetryAfter(h, nil)
		if until == nil {
			t.Fatal("esperado non-nil")
		}
		// Deve ser ~60s no futuro.
		d := time.Until(*until)
		if d < 50*time.Second || d > 70*time.Second {
			t.Errorf("esperado ~60s, got %v", d)
		}
	})

	t.Run("header HTTP-date", func(t *testing.T) {
		future := time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)
		h := http.Header{"Retry-After": []string{future}}
		until := parseRetryAfter(h, nil)
		if until == nil {
			t.Fatal("esperado non-nil")
		}
	})

	t.Run("header inválido", func(t *testing.T) {
		h := http.Header{"Retry-After": []string{"not-a-date"}}
		until := parseRetryAfter(h, nil)
		if until != nil {
			t.Errorf("esperado nil para header inválido, got %v", *until)
		}
	})

	t.Run("body regex JSON", func(t *testing.T) {
		body := []byte(`{"error":{"retry-after": 120, "message":"rate limit"}}`)
		until := parseRetryAfter(http.Header{}, body)
		if until == nil {
			t.Fatal("esperado non-nil via regex body")
		}
		d := time.Until(*until)
		if d < 110*time.Second || d > 130*time.Second {
			t.Errorf("esperado ~120s, got %v", d)
		}
	})

	t.Run("nenhum", func(t *testing.T) {
		until := parseRetryAfter(http.Header{}, []byte(`{"error":"x"}`))
		if until != nil {
			t.Errorf("esperado nil, got %v", *until)
		}
	})
}

// TestSanitizeHint valida a sanitização de body do provedor.
func TestSanitizeHint(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"vazio", "", ""},
		{"newlines colapsados", "line1\nline2\nline3", "line1 line2 line3"},
		{"tabs colapsados", "a\t\t\tb", "a b"},
		{"truncado > 200", strings.Repeat("a", 300), strings.Repeat("a", 200) + "..."},
		{"preserva curto", "short message", "short message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeHint([]byte(tc.in))
			if got != tc.want {
				t.Errorf("sanitizeHint(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBuildTestChatBody valida que o body JSON está bem-formado e contem
// max_tokens=1 + o modelo informado. temperature é omitido de propósito
// (provedor aplica default; Kimi coding só aceita 1 — issue #33).
func TestBuildTestChatBody(t *testing.T) {
	body, err := buildTestChatBody("test-model")
	if err != nil {
		t.Fatalf("erro inesperado: %v", err)
	}
	s := string(body)
	if !strings.Contains(s, `"max_tokens":1`) {
		t.Errorf("body não contem max_tokens=1: %s", s)
	}
	if !strings.Contains(s, `"model":"test-model"`) {
		t.Errorf("body não contem o model: %s", s)
	}
	if !strings.Contains(s, `"stream":false`) {
		t.Errorf("body não contem stream=false: %s", s)
	}
	if strings.Contains(s, "temperature") {
		t.Errorf("body não deve conter temperature (default do provedor): %s", s)
	}
}

// TestWipeBytes confirma que wipeBytes zera o slice.
func TestWipeBytes(t *testing.T) {
	b := []byte{1, 2, 3, 4, 5}
	wipeBytes(b)
	for i, v := range b {
		if v != 0 {
			t.Errorf("byte %d não zerado: %d", i, v)
		}
	}
}

// TestFormatTransientLimitMessage valida a mensagem de limite concorrente
// transitório (403 ou 429): deve deixar claro que o status da chave NÃO foi
// alterado (issue #33, #66) e citar o status recebido.
func TestFormatTransientLimitMessage(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		msg := formatTransientLimitMessage(status, 569*time.Millisecond)
		if !strings.Contains(msg, "transitório") {
			t.Errorf("%d: esperava 'transitório' na mensagem: %s", status, msg)
		}
		if !strings.Contains(msg, "não alterado") {
			t.Errorf("%d: esperava 'não alterado' na mensagem: %s", status, msg)
		}
		if !strings.Contains(msg, fmt.Sprintf("(%d)", status)) {
			t.Errorf("%d: esperava o status na mensagem: %s", status, msg)
		}
		if !strings.Contains(msg, "569ms") {
			t.Errorf("%d: esperava latência na mensagem: %s", status, msg)
		}
	}
}

// TestFormatNotPersistedMessage (#66): entre os resultados que não alteram o
// status, a recusa de concorrência — em 403 E em 429 — recebe a mensagem de
// limite transitório; 5xx e 4xx não mapeados recebem a mensagem genérica do
// provedor. Um 429 de cota nunca cai aqui (persiste), mas se caísse seria
// genérico — o detector é o que decide.
func TestFormatNotPersistedMessage(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       []byte
		hint       string
		want       string // trecho obrigatório
		notWant    string // trecho proibido
	}{
		{"403 Kimi concorrência → transitório", "kimi", 403, []byte(`{"error":{"message":"You've reached your concurrent request limit.","type":"access_terminated_error"}}`), "You've reached your concurrent request limit.", "transitório", "HTTP 403"},
		{"429 Kimi concorrência → transitório", "kimi", 429, []byte(`{"error":{"message":"You've reached your concurrent request limit.","type":"rate_limit_error"}}`), "You've reached your concurrent request limit.", "transitório", "HTTP 429"},
		{"429 Z.ai 1302 → transitório", "zai", 429, []byte(`{"error":{"code":"1302","msg":"concurrent request limit"}}`), "concurrent request limit", "(429)", "hint"},
		{"500 → genérico com hint", "kimi", 500, []byte(`{"error":"internal"}`), "internal", "erro do provedor (HTTP 500)", "transitório"},
		{"502 sem hint → genérico", "kimi", 502, nil, "", "HTTP 502", "transitório"},
		{"404 → genérico", "kimi", 404, []byte(`not found`), "not found", "HTTP 404", "transitório"},
		{"429 de cota → genérico (não é concorrência)", "kimi", 429, []byte(`You've reached your usage limit for this period.`), "usage limit", "HTTP 429", "transitório"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatNotPersistedMessage(tc.slug, tc.statusCode, tc.body, 100*time.Millisecond, tc.hint)
			if !strings.Contains(got, tc.want) {
				t.Errorf("mensagem = %q, want trecho %q", got, tc.want)
			}
			if strings.Contains(got, tc.notWant) {
				t.Errorf("mensagem = %q, não deveria conter %q", got, tc.notWant)
			}
		})
	}
}

// TestFormatProviderMessage valida mensagens da UI.
func TestFormatProviderMessage(t *testing.T) {
	msg := formatProviderMessage(500, 100*time.Millisecond, "internal error")
	if !strings.Contains(msg, "500") {
		t.Errorf("esperava status code na mensagem: %s", msg)
	}
	if !strings.Contains(msg, "internal error") {
		t.Errorf("esperava hint na mensagem: %s", msg)
	}
}

// TestFormatDisabledMessage valida mensagens quando chave é desativada.
func TestFormatDisabledMessage(t *testing.T) {
	until := time.Now().Add(1 * time.Hour)
	msg := formatDisabledMessage(429, domain.ReasonQuotaExceeded, &until, 100*time.Millisecond)
	if !strings.Contains(msg, "429") {
		t.Errorf("esperava 429: %s", msg)
	}
	if !strings.Contains(msg, "quota_exceeded") {
		t.Errorf("esperava reason: %s", msg)
	}
	if !strings.Contains(msg, "reativação em") {
		t.Errorf("esperava data de reativação: %s", msg)
	}
}

// TestRetryAfterHeaderNaResposta simula um provedor que responde 429 com
// Retry-After: 60 e valida que decideTestAction extrai corretamente.
// Este é um teste de integração do fluxo de decisão (sem DB).
func TestRetryAfterHeaderNaResposta(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	defer srv.Close()

	// Reaproveita o parser num cenário end-to-end via HTTP (valida que o header
	// chega corretamente ao decideTestAction via http.Header).
	resp, err := http.Get(srv.URL) // #nosec G107 -- test server
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	newStatus, reason, until, persist := decideTestAction("kimi", resp.StatusCode, resp.Header, nil, nil)
	if newStatus != string(domain.KeyStatusAutoDisabled) {
		t.Errorf("newStatus = %q, want auto_disabled", newStatus)
	}
	if reason != domain.ReasonQuotaExceeded {
		t.Errorf("reason = %q, want quota_exceeded", reason)
	}
	if !persist {
		t.Errorf("esperava persist=true")
	}
	if until == nil {
		t.Fatalf("esperava until non-nil")
	}
	d := time.Until(*until)
	if d < 50*time.Second || d > 70*time.Second {
		t.Errorf("esperava ~60s, got %v", d)
	}
}
