package routing

import (
	"strings"
	"testing"
)

// =============================================================================
// IsConcurrencyRefusal — detector único de recusa por limite de requisições
// simultâneas (issue #66, RF-20). Amostras reais dos provedores: Kimi Code
// (403 da produção, 429 da documentação oficial) e Z.ai (códigos 1302/3009 em
// 429; 1305 é capacidade do modelo, não concorrência).
// =============================================================================

// Amostras reais usadas aqui e nos testes do chain/engine/tester (#66).
const (
	// kimiConcurrencyBody é o corpo real do Kimi Code — chega em 403 na
	// produção (type access_terminated_error) e em 429 na doc oficial
	// (type rate_limit_error).
	kimiConcurrencyBody = `{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again.","type":"access_terminated_error"}}`
	kimiQuota429Body    = `You've reached your usage limit for this period. Your quota will be refreshed in the next period.`
	kimiPlan403Body     = `Your current subscription does not have access to k3. Upgrade to an Moderato plan or above.`
	zaiConcurrency429   = `{"error":{"code":"1302","msg":"Your account reached the concurrent request limit, please try again later."}}`
	zai3009Body         = `{"code":3009,"msg":"model concurrency limit"}`
	zai1305Body         = `{"error":{"code":"1305","msg":"The model is at capacity, please try again later."}}`
)

func TestIsConcurrencyRefusal(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		statusCode int
		body       string
		want       bool
	}{
		// --- Positivas: amostras reais ---
		{
			name:       "Kimi 403 da produção (access_terminated_error)",
			slug:       "kimi",
			statusCode: 403,
			body:       kimiConcurrencyBody,
			want:       true,
		},
		{
			name:       "Kimi 429 da documentação oficial (rate_limit_error)",
			slug:       "kimi",
			statusCode: 429,
			body:       `{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again.","type":"rate_limit_error"}}`,
			want:       true,
		},
		{
			name:       "Z.ai 429 código 1302 (sem texto de concorrência no corpo)",
			slug:       "zai",
			statusCode: 429,
			body:       `{"error":{"code":"1302","msg":"Rate limit reached, please try again later."}}`,
			want:       true,
		},
		{
			name:       "Z.ai 429 código 3009 numérico (modelo concurrency limit)",
			slug:       "z-ai",
			statusCode: 429,
			body:       zai3009Body,
			want:       true,
		},
		{
			name:       "Z.ai 429 código 3009 sem texto de concorrência (só o código)",
			slug:       "zai",
			statusCode: 429,
			body:       `{"code":3009,"msg":"busy"}`,
			want:       true,
		},
		{
			name:       "slug Z.ai com espaços/maiúsculas",
			slug:       " ZAI ",
			statusCode: 429,
			body:       zaiConcurrency429,
			want:       true,
		},
		// --- Positivas: regra de texto, qualquer provedor ---
		{"concurrency_limit_exceeded", "deepseek", 429, `{"error":{"type":"concurrency_limit_exceeded","message":"too many in flight"}}`, true},
		{"concurrency limit", "openai", 403, `Concurrency limit exceeded, please retry`, true},
		{"case-insensitive", "kimi", 429, `CONCURRENT REQUEST LIMIT`, true},
		{"concurrent limit (sem request)", "kimi", 429, `concurrent limit reached`, true},
		{"slug vazio: a regra de texto não depende do provedor", "", 429, `concurrent request limit`, true},
		{"provedor desconhecido: a regra de texto não depende do provedor", "deepseek", 403, `concurrent request limit`, true},
		// --- Negativas: amostras reais ---
		{
			name:       "Z.ai 1305 (falta de capacidade do modelo — não é concorrência)",
			slug:       "zai",
			statusCode: 429,
			body:       zai1305Body,
			want:       false,
		},
		{
			name:       "Kimi 429 de cota (usage limit for this period)",
			slug:       "kimi",
			statusCode: 429,
			body:       kimiQuota429Body,
			want:       false,
		},
		{
			name:       "Kimi 403 de plano (does not have access)",
			slug:       "moonshot",
			statusCode: 403,
			body:       kimiPlan403Body,
			want:       false,
		},
		// --- Negativas: status ---
		{"status 0 (falha de stream sem status)", "kimi", 0, `concurrent request limit`, false},
		{"status 200", "kimi", 200, `concurrent request limit`, false},
		{"401 com texto de concorrência", "kimi", 401, `concurrent request limit`, false},
		{"409 com texto de concorrência", "kimi", 409, `concurrent request limit`, false},
		{"500 com texto de concorrência", "kimi", 500, `concurrent request limit`, false},
		// --- Negativas: regra da Z.ai só vale em 429 e só na Z.ai ---
		{"Z.ai 1302 em 403 (em 403 é auth/assinatura)", "zai", 403, `{"error":{"code":"1302"}}`, false},
		{"código 1302 em provedor que não é Z.ai", "kimi", 429, `{"error":{"code":"1302"}}`, false},
		{"Z.ai 1302 em 403 com slug kimi", "kimi", 403, `{"error":{"code":"1302"}}`, false},
		{"Z.ai código desconhecido", "zai", 429, `{"error":{"code":"1316"}}`, false},
		{"Z.ai 403 sem código", "zai", 403, `{"error":{"message":"forbidden"}}`, false},
		// --- Negativas: corpo ---
		{"corpo vazio", "kimi", 429, ``, false},
		{"403 de auth comum", "kimi", 403, `{"error":{"message":"forbidden"}}`, false},
		{"rate limit sem concurrent", "kimi", 429, `{"error":{"message":"rate limit exceeded"}}`, false},
		{"429 com Retry-After de cota", "kimi", 429, `{"error":{"retry-after": 3600}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsConcurrencyRefusal(tc.slug, tc.statusCode, []byte(tc.body)); got != tc.want {
				t.Errorf("IsConcurrencyRefusal(%q, %d, %q) = %v, want %v", tc.slug, tc.statusCode, tc.body, got, tc.want)
			}
		})
	}
}

// A regra da #33 passa a valer também para 429: o mesmo corpo do Kimi é
// transitório nos dois status — e não é auth nem cota em nenhum deles.
func TestIsConcurrencyRefusal_Kimi403And429(t *testing.T) {
	for _, status := range []int{403, 429} {
		if !IsConcurrencyRefusal("kimi", status, []byte(kimiConcurrencyBody)) {
			t.Errorf("Kimi %d com corpo de concorrência deveria ser recusa de concorrência", status)
		}
	}
}

// Corpo nil (rede/body ausente) e corpo maior que 4 KB: o detector olha só
// os primeiros 4 KB — o mesmo teto do readErrorBody do chain.
func TestIsConcurrencyRefusal_BodyLimits(t *testing.T) {
	if IsConcurrencyRefusal("kimi", 429, nil) {
		t.Error("corpo nil não deveria casar")
	}
	pad := strings.Repeat("x", concurrencyBodyMaxBytes)
	if IsConcurrencyRefusal("kimi", 429, []byte(pad+kimiConcurrencyBody)) {
		t.Error("texto depois de 4 KB não deveria ser examinado")
	}
	if !IsConcurrencyRefusal("kimi", 429, []byte(`concurrent request limit`+pad)) {
		t.Error("texto dentro dos primeiros 4 KB deveria casar mesmo com corpo maior")
	}
}

// Função PURA: mesma entrada, mesma saída, sem efeito colateral entre
// chamadas — e segura sob concorrência (regexes package-level imutáveis).
func TestIsConcurrencyRefusal_PureAndConcurrent(t *testing.T) {
	body := []byte(kimiConcurrencyBody)
	for i := 0; i < 3; i++ {
		if !IsConcurrencyRefusal("kimi", 403, body) || !IsConcurrencyRefusal("kimi", 429, body) {
			t.Fatalf("chamada %d: resultado mudou entre invocações idênticas", i)
		}
		if IsConcurrencyRefusal("kimi", 500, body) {
			t.Fatalf("chamada %d: 500 não deveria casar", i)
		}
	}
}
