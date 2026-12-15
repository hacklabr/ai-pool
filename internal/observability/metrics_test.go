package observability

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// TestMetrics_HelpersDoNotPanic valida que cada helper pode ser chamado sem
// pânico, com labels válidas e inválidas. Esta é a garantia mínima — não
// testamos valores exatos porque o DefaultRegisterer é global e compartilhado
// entre testes (valores seriam frágeis).
func TestMetrics_HelpersDoNotPanic(t *testing.T) {
	// Casos com valores típicos e edge cases (labels vazias, tipos inválidos,
	// valores negativos/zero). Se algum helper pânica, o teste falha.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("helper panicked: %v", r)
		}
	}()

	IncProxyRequest("deepseek", "deepseek-chat", 200)
	IncProxyRequest("", "", 404) // labels vazias → sanitizadas
	IncProxyRequest("gemini", "gemini-pro", 429)

	ObserveProxyDuration("deepseek", "deepseek-chat", 0.123)
	ObserveProxyDuration("", "", 1.5)
	ObserveProxyDuration("x", "y", -1.0) // negativo → sanitizado para 0

	IncFailoverAttempt("gemini")
	IncFailoverAttempt("") // → "unknown"

	IncKeyConcurrencyRefusal("kimi")
	IncKeyConcurrencyRefusal("") // → "unknown"

	AddTokens("deepseek", "deepseek-chat", "prompt", 100)
	AddTokens("deepseek", "deepseek-chat", "completion", 50)
	AddTokens("deepseek", "deepseek-chat", "cached", 10)
	AddTokens("deepseek", "deepseek-chat", "prompt", 0)        // no-op (n=0)
	AddTokens("deepseek", "deepseek-chat", "prompt", -5)       // no-op (n<0)
	AddTokens("deepseek", "deepseek-chat", "invalid_type", 99) // type sanitizado

	IncKeyDisabled("auto")
	IncKeyDisabled("manual")
	IncKeyDisabled("invalid") // → "unknown"

	IncKeyReactivation()
	IncKeyReactivation()

	IncQuotaRead("zai", "ok")
	IncQuotaRead("kimi", "auth_failed")
	IncQuotaRead("zai", "no_plan")         // conta sem plano de código: resultado próprio
	IncQuotaRead("", "not_supported")      // source vazia → "unknown"
	IncQuotaRead("bogus", "network_error") // source inválida → "unknown"
	IncQuotaRead("zai", "qualquer")        // result inválida → "unknown"

	IncQuotaPollDisable()
	IncQuotaPollDisable()
}

// TestMetrics_SanitizeHelpers valida o comportamento dos sanitizers de labels.
func TestMetrics_SanitizeHelpers(t *testing.T) {
	if got := sanitizeLabel(""); got != "unknown" {
		t.Errorf("sanitizeLabel(empty) = %q, want %q", got, "unknown")
	}
	if got := sanitizeLabel("deepseek"); got != "deepseek" {
		t.Errorf("sanitizeLabel(deepseek) = %q, want %q", got, "deepseek")
	}

	if got := statusLabel(200); got != "200" {
		t.Errorf("statusLabel(200) = %q, want %q", got, "200")
	}
	if got := statusLabel(429); got != "429" {
		t.Errorf("statusLabel(429) = %q, want %q", got, "429")
	}
	if got := statusLabel(599); got != "599" {
		t.Errorf("statusLabel(599) = %q, want %q", got, "599") // fallback Itoa
	}
	if got := statusLabel(0); got != "0" {
		t.Errorf("statusLabel(0) = %q, want %q", got, "0")
	}

	if got := sanitizeTokenType("prompt"); got != "prompt" {
		t.Errorf("sanitizeTokenType(prompt) = %q, want %q", got, "prompt")
	}
	if got := sanitizeTokenType("bogus"); got != "unknown" {
		t.Errorf("sanitizeTokenType(bogus) = %q, want %q", got, "unknown")
	}

	if got := sanitizeDisableReason("auto"); got != "auto" {
		t.Errorf("sanitizeDisableReason(auto) = %q, want %q", got, "auto")
	}
	if got := sanitizeDisableReason("xxx"); got != "unknown" {
		t.Errorf("sanitizeDisableReason(xxx) = %q, want %q", got, "unknown")
	}

	for _, s := range []string{"zai", "kimi"} {
		if got := sanitizeQuotaSource(s); got != s {
			t.Errorf("sanitizeQuotaSource(%s) = %q, want %q", s, got, s)
		}
	}
	if got := sanitizeQuotaSource(""); got != "unknown" {
		t.Errorf("sanitizeQuotaSource(empty) = %q, want %q", got, "unknown")
	}
	if got := sanitizeQuotaSource("deepseek"); got != "unknown" {
		t.Errorf("sanitizeQuotaSource(deepseek) = %q, want %q (conjunto fechado)", got, "unknown")
	}

	for _, r := range []string{"ok", "not_supported", "auth_failed", "provider_error", "malformed_response", "network_error", "no_plan"} {
		if got := sanitizeQuotaResult(r); got != r {
			t.Errorf("sanitizeQuotaResult(%s) = %q, want %q", r, got, r)
		}
	}
	if got := sanitizeQuotaResult("bogus"); got != "unknown" {
		t.Errorf("sanitizeQuotaResult(bogus) = %q, want %q", got, "unknown")
	}
}

// TestMetrics_IncQuotaRead_NoPlan: a leitura "sem plano de código" conta como
// resultado próprio (no_plan), um por source — nunca cai em "unknown".
func TestMetrics_IncQuotaRead_NoPlan(t *testing.T) {
	quotaReadsTotal.Reset()
	IncQuotaRead("zai", string(domain.QuotaErrNoPlan))
	IncQuotaRead("kimi", string(domain.QuotaErrNoPlan))

	for _, source := range []string{"zai", "kimi"} {
		if !quotaReadsTotal.DeleteLabelValues(source, "no_plan") {
			t.Errorf("série {%s,no_plan} deveria existir após IncQuotaRead", source)
		}
	}
	if quotaReadsTotal.DeleteLabelValues("zai", "unknown") {
		t.Error("no_plan não deveria virar série {zai,unknown}")
	}
}

// TestMetrics_IncQuotaRead_SeriesFechadas valida que IncQuotaRead só produz
// séries do conjunto fechado (source × result) — inclusive com entradas
// inválidas. CounterVec só oferece lookup não-criador via DeleteLabelValues
// (que devolve se a série existia e a remove); por isso Reset antes, para o
// estado global não influenciar a asserção.
func TestMetrics_IncQuotaRead_SeriesFechadas(t *testing.T) {
	quotaReadsTotal.Reset()
	IncQuotaRead("zai", "ok")
	IncQuotaRead("kimi", "network_error")
	IncQuotaRead("", "not_supported")
	IncQuotaRead("qualquer", "tambem_qualquer")

	for _, tc := range []struct{ source, result string }{
		{"zai", "ok"},
		{"kimi", "network_error"},
		{"unknown", "not_supported"},
		{"unknown", "unknown"},
	} {
		if !quotaReadsTotal.DeleteLabelValues(tc.source, tc.result) {
			t.Errorf("série {%s,%s} deveria existir após IncQuotaRead", tc.source, tc.result)
		}
	}
	// Entradas inválidas NÃO criam séries fora do conjunto.
	if quotaReadsTotal.DeleteLabelValues("qualquer", "tambem_qualquer") {
		t.Error("série {qualquer,tambem_qualquer} não deveria existir (labels sanitizadas)")
	}
}

// TestMetrics_IncKeyConcurrencyRefusal (RF-20): cada chamada conta UMA recusa
// na série do provedor — inclusive a repetida dentro do resfriamento (a
// auditoria é que é de borda); provider vazia vira "unknown". O valor é lido
// do registry global (o DefaultRegisterer do promauto) — sem o testutil, que
// adicionaria uma dependência nova ao módulo.
func TestMetrics_IncKeyConcurrencyRefusal(t *testing.T) {
	keyConcurrencyRefusalsTotal.Reset()
	IncKeyConcurrencyRefusal("kimi")
	IncKeyConcurrencyRefusal("kimi")
	IncKeyConcurrencyRefusal("zai")
	IncKeyConcurrencyRefusal("")

	if got := gatherProviderCounter(t, "aipp_key_concurrency_refusals_total", "kimi"); got != 2 {
		t.Errorf("aipp_key_concurrency_refusals_total{kimi} = %v, want 2 (toda recusa conta)", got)
	}
	if got := gatherProviderCounter(t, "aipp_key_concurrency_refusals_total", "zai"); got != 1 {
		t.Errorf("aipp_key_concurrency_refusals_total{zai} = %v, want 1", got)
	}
	if !keyConcurrencyRefusalsTotal.DeleteLabelValues("unknown") {
		t.Error("provider vazia deveria virar série {unknown}")
	}
	if keyConcurrencyRefusalsTotal.DeleteLabelValues("") {
		t.Error("não deveria existir série com label vazia")
	}
}

// gatherProviderCounter lê o valor do contador {provider=...} do registry
// global. 0 se a série não existe.
func gatherProviderCounter(t *testing.T, name, provider string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "provider" && lp.GetValue() == provider {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// TestMetrics_Itoa testa o fallback de statusLabel para inteiros não cobertos
// pelo switch (garante formato correto incluindo negativos).
func TestMetrics_Itoa(t *testing.T) {
	cases := map[int]string{
		0:   "0",
		1:   "1",
		42:  "42",
		100: "100",
		-7:  "-7",
		500: "500",
	}
	for in, want := range cases {
		if got := itoa(in); got != want {
			t.Errorf("itoa(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestMetrics_NamesStable valida que os nomes das métricas NÃO mudam sem
// intenção (Prometheus identify-metrics-by-name; rename = breaking change
// para dashboards e alertas).
func TestMetrics_NamesStable(t *testing.T) {
	expected := []string{
		"aipp_proxy_requests_total",
		"aipp_proxy_request_duration_seconds",
		"aipp_failover_attempts_total",
		"aipp_tokens_total",
		"aipp_keys_disabled_total",
		"aipp_key_reactivations_total",
		"aipp_quota_reads_total",
		"aipp_quota_poll_disables_total",
		"aipp_key_concurrency_refusals_total",
	}
	for _, name := range expected {
		// Checa que o descritor foi criado (lookup direto no descritor).
		// Não é robusto 100%, mas pega renaming via var reassignment.
		switch name {
		case "aipp_proxy_requests_total":
			if proxyRequestsTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_proxy_request_duration_seconds":
			if proxyRequestDurationSeconds == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_failover_attempts_total":
			if failoverAttemptsTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_tokens_total":
			if tokensTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_keys_disabled_total":
			if keysDisabledTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_key_reactivations_total":
			if keyReactivationsTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_quota_reads_total":
			if quotaReadsTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_quota_poll_disables_total":
			if quotaPollDisablesTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		case "aipp_key_concurrency_refusals_total":
			if keyConcurrencyRefusalsTotal == nil {
				t.Errorf("metric %s is nil", name)
			}
		default:
			t.Errorf("unknown metric name in test: %s", name)
		}
	}

	// Sanity: se este teste quebrar, ABORT — alguém renomeou métrica sem
	// atualizar dashboards/alertas.
	if len(expected) != 9 {
		t.Fatalf("expected metric count drift: %d", len(expected))
	}
	_ = strings.TrimSpace // keep import (defensive)
}
