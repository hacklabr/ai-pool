package routing

import (
	"net/http"
	"regexp"
	"strings"
)

// =============================================================================
// Detector único de recusa por limite de requisições simultâneas (issue #66,
// RF-20, ADR-0020).
//
// Os planos Z.ai GLM Coding e Kimi Code limitam quantas requisições podem
// estar em curso ao mesmo tempo na conta. Quando o limite é atingido, o
// provedor recusa a requisição com 403 ou 429 — status que, para todo o
// resto, indicam auth ou cota. Esta função PURA (sem I/O, sem estado,
// thread-safe) distingue a recusa de concorrência das demais pelo corpo da
// resposta. Serve ao roteamento (FailoverChain, ClassifyLimitLayer,
// ClassifyErrorClass) e ao teste de chaves (admin): a regra da #33 — o 403
// "concurrent request limit" do Kimi é transitório e não diz nada sobre a
// validade da chave — passa a valer também para 429.
//
// Recusa assim identificada NUNCA é erro da chave: não conta para o
// auto-disable, não dispara a espera progressiva e não grava `auth`.
// =============================================================================

// concurrencyBodyMaxBytes é o tanto do corpo examinado pelo detector — o
// mesmo teto de readErrorBody (o chain só carrega 4 KB de um corpo de erro).
const concurrencyBodyMaxBytes = 4096

// regexes compiladas uma vez (imutáveis; thread-safe após MustCompile).
var (
	// Texto de concorrência do Kimi Code, em 403 (produção) ou 429
	// (documentação oficial): "You've reached your concurrent request limit".
	reConcurrentLimit = regexp.MustCompile(`(?i)concurrent (request )?limit`)
	// Demais textos de concorrência vistos em provedores compatíveis.
	reConcurrencyText = regexp.MustCompile(`(?i)concurrency_limit_exceeded|concurrency limit`)
)

// IsConcurrencyRefusal reporta se a resposta do provedor é uma recusa por
// limite de requisições simultâneas — transitória: o provedor pede que as
// requisições em curso terminem antes de tentar de novo.
//
// Regras:
//
//   - Status fora de {403, 429} → false (inclusive 0: falha de stream sem
//     status — segue o caminho de hoje, com penalização).
//   - Texto (qualquer provedor, case-insensitive, corpo de até 4 KB) casando
//     `concurrent (request )?limit`, `concurrency_limit_exceeded` ou
//     `concurrency limit` → true.
//   - Z.ai (slug "zai"/"z-ai") com 429 e código 1302 ou 3009 no corpo JSON
//     (`"code":"1302"` ou `"code":1302`) → true. O 1305 (falta de capacidade
//     do modelo — não é concorrência da conta) → false. O código só vale em
//     429: em 403 a Z.ai fala de auth/assinatura.
func IsConcurrencyRefusal(providerSlug string, statusCode int, body []byte) bool {
	switch statusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
	default:
		return false
	}
	if len(body) > concurrencyBodyMaxBytes {
		body = body[:concurrencyBodyMaxBytes]
	}
	if reConcurrentLimit.Match(body) || reConcurrencyText.Match(body) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(providerSlug)) {
	case "zai", "z-ai":
		if statusCode != http.StatusTooManyRequests {
			return false
		}
		m := reZaiCode.FindSubmatch(body)
		if len(m) < 2 {
			return false
		}
		switch string(m[1]) {
		case "1302", "3009":
			return true
		}
	}
	return false
}
