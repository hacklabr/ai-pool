package routing

import (
	"testing"
	"time"
)

// =============================================================================
// ClassifyLimitLayer — amostras REAIS dos provedores (issue #19).
// Z.ai: códigos numéricos no body JSON; Kimi: textos das mensagens.
// =============================================================================

func TestClassifyLimitLayer_Zai(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
		wantLayer  string
		wantReset  string // RFC3339 esperado; vazio = nil
	}{
		{
			name:       "1308 janela 5h (amostra real)",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1308","message":"Limit of usage is reached for 40 requests in 5 hours, limit will be reset at 2026-08-13T19:00:00Z"}}`,
			wantLayer:  LimitLayerWindow5h,
			wantReset:  "2026-08-13T19:00:00Z",
		},
		{
			name:       "1308 sem unidade → fallback weekly",
			slug:       "z-ai",
			statusCode: 429,
			body:       `{"error":{"code":"1308","message":"Limit of usage reached"}}`,
			wantLayer:  LimitLayerWeekly,
		},
		{
			name:       "1310 semanal por texto de unidade",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1310","message":"Limit of usage is reached for 240 requests in 7 days, limit will be reset at 2026-08-17T19:00:00Z"}}`,
			wantLayer:  LimitLayerWeekly,
			wantReset:  "2026-08-17T19:00:00Z",
		},
		{
			name:       "1310 mensal por texto de unidade",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1310","message":"monthly limit reached for this subscription"}}`,
			wantLayer:  LimitLayerMonthly,
		},
		{
			name:       "1113 saldo insuficiente",
			slug:       "zai",
			statusCode: 402,
			body:       `{"error":{"code":"1113","message":"Insufficient balance"}}`,
			wantLayer:  LimitLayerBalance,
		},
		{
			name:       "1309 plano expirado → other",
			slug:       "zai",
			statusCode: 403,
			body:       `{"error":{"code":"1309","message":"subscription expired"}}`,
			wantLayer:  LimitLayerOther,
		},
		{
			name:       "1316 janela 5h",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1316","message":"5 hours window limit"}}`,
			wantLayer:  LimitLayerWindow5h,
		},
		{
			name:       "1317 janela 5h sem unidade",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1317","message":"quota reached"}}`,
			wantLayer:  LimitLayerWindow5h,
		},
		{
			name:       "1320 semanal por unidade",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1320","message":"usage limit, reset in 7 days"}}`,
			wantLayer:  LimitLayerWeekly,
		},
		{
			name:       "1321 sem unidade → other",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1321","message":"usage limit reached"}}`,
			wantLayer:  LimitLayerOther,
		},
		{
			name:       "next_flush_time extraído como resetAt",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1308","message":"limit reached"},"next_flush_time":"2026-08-13T21:30:00Z"}`,
			wantLayer:  LimitLayerWeekly,
			wantReset:  "2026-08-13T21:30:00Z",
		},
		{
			name:       "código desconhecido → other",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"9999","message":"mystery"}}`,
			wantLayer:  LimitLayerOther,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer, resetAt := ClassifyLimitLayer(tc.slug, tc.statusCode, tc.body)
			if layer != tc.wantLayer {
				t.Errorf("layer = %q, want %q", layer, tc.wantLayer)
			}
			if tc.wantReset == "" {
				if resetAt != nil {
					t.Errorf("resetAt = %v, want nil", resetAt)
				}
				return
			}
			if resetAt == nil {
				t.Fatalf("resetAt = nil, want %s", tc.wantReset)
			}
			want, err := time.Parse(time.RFC3339, tc.wantReset)
			if err != nil {
				t.Fatalf("fixture inválida: %v", err)
			}
			if !resetAt.Equal(want) {
				t.Errorf("resetAt = %v, want %v", resetAt, want)
			}
		})
	}
}

func TestClassifyLimitLayer_Kimi(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
		wantLayer  string
	}{
		{
			name:       "janela 5h (amostra real)",
			slug:       "kimi",
			statusCode: 429,
			body:       `You've reached your usage limit for this period. Your quota will be refreshed in the next period.`,
			wantLayer:  LimitLayerWindow5h,
		},
		{
			name:       "mensal (amostra real; contém billing cycle — monthly deve vencer)",
			slug:       "kimi",
			statusCode: 429,
			body:       `You've reached kimi monthly usage limit for this billing cycle.`,
			wantLayer:  LimitLayerMonthly,
		},
		{
			name:       "ciclo de cobrança 403 → semanal (amostra real)",
			slug:       "kimi",
			statusCode: 403,
			body:       `You've reached your usage limit for this billing cycle. Your quota will be refreshed in the next cycle.`,
			wantLayer:  LimitLayerWeekly,
		},
		{
			name:       "tier sem acesso (amostra real)",
			slug:       "moonshot",
			statusCode: 401,
			body:       `Your current subscription does not have access to k3. Upgrade to an Moderato plan or above.`,
			wantLayer:  LimitLayerTier,
		},
		{
			name:       "texto desconhecido → other",
			slug:       "kimi",
			statusCode: 429,
			body:       `something else entirely`,
			wantLayer:  LimitLayerOther,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer, _ := ClassifyLimitLayer(tc.slug, tc.statusCode, tc.body)
			if layer != tc.wantLayer {
				t.Errorf("layer = %q, want %q", layer, tc.wantLayer)
			}
		})
	}
}

// Textos REAIS das três janelas do Kimi (capturados no pool em 2026-12-15,
// issue #72). Antes, semanal e 5h não casavam com nenhuma regra de
// classifyKimi e viravam other — a semanal passava a ser corrigida pela
// leitura como se fosse janela desconhecida, e a de 5h perdia a classe
// "quota" no ClassifyErrorClass.
const (
	kimiMonthlyRealBody = `{"error":{"message":"You've reached your monthly usage limit for this billing cycle. Your quota will reset in the next cycle. Please wait for the next billing cycle to continue."}}`
	kimiWeeklyRealBody  = `{"error":{"message":"You've reached your weekly (7-day) usage limit. Your quota will reset when the current 7-day window ends. You can retry later."}}`
	kimi5hRealBody      = `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends. You can retry later."}}`
)

// TestClassifyLimitLayer_Kimi_TextosReaisDasJanelas: os três textos reais
// do Kimi viram a camada certa — mensal, semanal e 5h —, sem data parseável
// (a mensagem não traz horário; a data vem da leitura ou da renovação do
// plano). Vale para os dois slugs.
func TestClassifyLimitLayer_Kimi_TextosReaisDasJanelas(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantLayer string
	}{
		{"mensal (amostra real)", kimiMonthlyRealBody, LimitLayerMonthly},
		{"semanal (amostra real)", kimiWeeklyRealBody, LimitLayerWeekly},
		{"5h (amostra real)", kimi5hRealBody, LimitLayerWindow5h},
	}
	for _, slug := range []string{"kimi", "moonshot"} {
		for _, tc := range cases {
			t.Run(slug+"/"+tc.name, func(t *testing.T) {
				layer, resetAt := ClassifyLimitLayer(slug, 429, tc.body)
				if layer != tc.wantLayer {
					t.Errorf("layer = %q, want %q", layer, tc.wantLayer)
				}
				if resetAt != nil {
					t.Errorf("resetAt = %v, want nil (o texto não traz data)", resetAt)
				}
			})
		}
	}
}

func TestClassifyLimitLayer_UnknownProvider(t *testing.T) {
	layer, resetAt := ClassifyLimitLayer("deepseek", 429, `rate limited, retry at 2026-08-13T19:00:00Z`)
	if layer != LimitLayerOther {
		t.Errorf("layer = %q, want other", layer)
	}
	// resetAt ainda é extraído best-effort.
	if resetAt == nil {
		t.Error("resetAt = nil, want parsed RFC3339")
	}
}

// Recusa de concorrência (issue #66) é classificada ANTES das regras por
// provedor: vale para qualquer provedor, em 403 e em 429 — e as amostras que
// não são concorrência (cota, plano, 1305) seguem como antes.
func TestClassifyLimitLayer_Concurrency(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
		wantLayer  string
	}{
		{"Kimi 403 da produção → concurrency (antes seria other/auth)", "kimi", 403, kimiConcurrencyBody, LimitLayerConcurrency},
		{"Kimi 429 da doc oficial → concurrency (antes seria other)", "moonshot", 429, kimiConcurrencyBody, LimitLayerConcurrency},
		{"Z.ai 429 código 1302 → concurrency (antes seria other)", "zai", 429, zaiConcurrency429, LimitLayerConcurrency},
		{"Z.ai 429 código 3009 → concurrency", "z-ai", 429, zai3009Body, LimitLayerConcurrency},
		{"Z.ai 429 código 3009 sem texto → concurrency (pelo código)", "zai", 429, `{"code":3009,"msg":"busy"}`, LimitLayerConcurrency},
		{"provedor desconhecido com texto de concorrência → concurrency", "deepseek", 429, `{"error":{"type":"concurrency_limit_exceeded"}}`, LimitLayerConcurrency},
		// Negativas: o resto do vocabulário não muda.
		{"Z.ai 429 1305 (capacidade) → other, como antes", "zai", 429, zai1305Body, LimitLayerOther},
		{"Z.ai 1302 em 403 → other (código só vale em 429)", "zai", 403, `{"error":{"code":"1302"}}`, LimitLayerOther},
		{"Kimi 429 de cota → window_5h, como antes", "kimi", 429, kimiQuota429Body, LimitLayerWindow5h},
		{"Kimi 403 de plano → tier, como antes", "kimi", 403, kimiPlan403Body, LimitLayerTier},
		{"Kimi 403 billing cycle → weekly, como antes", "kimi", 403, `You've reached your usage limit for this billing cycle.`, LimitLayerWeekly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer, _ := ClassifyLimitLayer(tc.slug, tc.statusCode, tc.body)
			if layer != tc.wantLayer {
				t.Errorf("layer = %q, want %q", layer, tc.wantLayer)
			}
		})
	}
}

// resetAt continua extraído best-effort numa recusa de concorrência — a
// classificação nova não descarta o que o body informa.
func TestClassifyLimitLayer_ConcurrencyKeepsResetAt(t *testing.T) {
	layer, resetAt := ClassifyLimitLayer("zai", 429,
		`{"error":{"code":"1302","message":"concurrent request limit, retry at 2026-08-13T19:00:00Z"}}`)
	if layer != LimitLayerConcurrency {
		t.Errorf("layer = %q, want %q", layer, LimitLayerConcurrency)
	}
	if resetAt == nil {
		t.Fatal("resetAt = nil, want data extraída do body")
	}
	want, err := time.Parse(time.RFC3339, "2026-08-13T19:00:00Z")
	if err != nil {
		t.Fatalf("fixture inválida: %v", err)
	}
	if !resetAt.Equal(want) {
		t.Errorf("resetAt = %v, want %v", resetAt, want)
	}
}

// =============================================================================
// ClassifyErrorClass — de-quebra (b): error_class no UsageEvent.
// =============================================================================

func TestClassifyErrorClass(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		name       string
		statusCode int
		slug       string
		body       string
		want       *string
	}{
		{"429 sem corpo → rate_limit", 429, "deepseek", "", strPtr("rate_limit")},
		{"429 Z.ai 1113 → quota", 429, "zai", `{"error":{"code":"1113"}}`, strPtr("quota")},
		{"429 Kimi período → quota", 429, "kimi", `You've reached your usage limit for this period.`, strPtr("quota")},
		// Textos reais das janelas semanal e 5h do Kimi (issue #72): antes
		// viravam other → rate_limit; agora são janela de plano → quota.
		{"429 Kimi semanal (texto real) → quota", 429, "kimi", kimiWeeklyRealBody, strPtr("quota")},
		{"429 Kimi 5h (texto real) → quota", 429, "moonshot", kimi5hRealBody, strPtr("quota")},
		{"429 Kimi mensal (texto real) → quota", 429, "kimi", kimiMonthlyRealBody, strPtr("quota")},
		// Recusa de concorrência (issue #66): nunca auth — mesmo em 403.
		{"403 Kimi concorrência → rate_limit (antes auth)", 403, "kimi", kimiConcurrencyBody, strPtr("rate_limit")},
		{"429 Kimi concorrência → rate_limit", 429, "kimi", kimiConcurrencyBody, strPtr("rate_limit")},
		{"429 Z.ai 1302 → rate_limit", 429, "zai", zaiConcurrency429, strPtr("rate_limit")},
		{"429 Z.ai 3009 → rate_limit", 429, "zai", zai3009Body, strPtr("rate_limit")},
		{"403 texto de concorrência em provedor desconhecido → rate_limit", 403, "deepseek", `concurrent request limit`, strPtr("rate_limit")},
		{"429 Z.ai 1305 (capacidade) → rate_limit, como antes", 429, "zai", zai1305Body, strPtr("rate_limit")},
		{"403 Z.ai 1302 → auth (código só vale em 429)", 403, "zai", `{"error":{"code":"1302"}}`, strPtr("auth")},
		{"401 → auth", 401, "zai", "", strPtr("auth")},
		{"403 → auth", 403, "kimi", "", strPtr("auth")},
		{"403 Kimi plano (does not have access) → auth, como antes", 403, "kimi", kimiPlan403Body, strPtr("auth")},
		{"500 → 5xx", 500, "zai", "", strPtr("5xx")},
		{"503 → 5xx", 503, "", "", strPtr("5xx")},
		{"200 → nil", 200, "zai", "", nil},
		{"400 → nil (erro do cliente)", 400, "zai", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyErrorClass(tc.statusCode, tc.slug, tc.body)
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("got %q, want nil", *got)
			case tc.want != nil && got == nil:
				t.Errorf("got nil, want %q", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Errorf("got %q, want %q", *got, *tc.want)
			}
		})
	}
}
