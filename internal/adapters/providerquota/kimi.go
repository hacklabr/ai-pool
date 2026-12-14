package providerquota

import (
	"net/http"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Leitor da Kimi — GET https://api.kimi.com/coding/v1/usages.
//
// Formato de referência: openchamber (providers/kimi.ts, utils/formatters.ts).
// Dois formatos convivem:
//
//   - novo (planos migrados, capturado em 2026-10-08): usages.limit_5h,
//     usages.limit_7d e usages.limit_month_total, cada um
//     {used_ratio (0..1), reset_time}. Quando `usages` é um objeto, o limits[]
//     do formato antigo é ignorado: ele repete a janela de 5h de forma mais
//     grosseira (e limit_month_code é uma fatia do mensal, não outra cota).
//     Se `usages` não render nenhuma janela, o formato antigo é tentado.
//   - antigo: usage {limit, used, remaining, resetTime} (janela semanal) e
//     limits[] com window {duration, timeUnit} + detail {limit, used,
//     remaining, resetTime}.
//
// A sonda sem credencial (2026-12-11) devolve HTTP 401 com
// {"error":{"message":"Invalid Authentication",...}}: aqui a recusa de
// autenticação chega pelo status, classificada por statusError.
// Formato desconhecido vira malformed_response — nunca número.
// =============================================================================

const (
	// sourceKimi identifica a origem na fotografia e no erro.
	sourceKimi = "kimi"
	// kimiUsageURL é a URL FIXA da API de uso da Kimi (constante de wiring;
	// nunca montada a partir de entrada).
	kimiUsageURL = "https://api.kimi.com/coding/v1/usages"

	// Unidades conhecidas de window.timeUnit.
	kimiUnitMinute = "TIME_UNIT_MINUTE"
	kimiUnitHour   = "TIME_UNIT_HOUR"
	kimiUnitDay    = "TIME_UNIT_DAY"

	kimiMinuteSeconds = 60
	kimiHourSeconds   = 3600
	kimiDaySeconds    = 24 * 3600
	kimiWeeklyLabel   = "semanal"
)

// kimiRatioSpec descreve uma janela do formato novo: a chave em `usages`, a
// classificação e a duração (0 quando o provedor não informa — o mensal).
type kimiRatioSpec struct {
	key      string
	kind     domain.QuotaWindowKind
	label    string
	duration time.Duration
}

// kimiRatioSpecs são as janelas do formato novo, na ordem fixa de exibição.
// limit_month_code fica fora de propósito: é a parcela de código do mensal,
// não uma segunda cota.
var kimiRatioSpecs = []kimiRatioSpec{
	{key: "limit_5h", kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour},
	{key: "limit_7d", kind: domain.QuotaWindowWeekly, label: kimiWeeklyLabel, duration: 7 * 24 * time.Hour},
	{key: "limit_month_total", kind: domain.QuotaWindowMonthly, label: "mensal", duration: 0},
}

// parseKimi interpreta a resposta da API de uso da Kimi:
//
//   - status 401/403 → auth_failed; qualquer outro ≠ 200 → provider_error;
//   - corpo 200: formato novo quando `usages` é objeto; sem janela dele (ou
//     sem `usages`), o formato antigo (`usage` + `limits[]`);
//   - nenhuma janela → malformed_response.
//
// KeyID, ProviderID e ReadAt ficam zero: quem chama carimba.
func parseKimi(status int, body []byte) (*domain.QuotaSnapshot, error) {
	if status != http.StatusOK {
		err := statusError(status, body)
		err.Source = sourceKimi
		return nil, err
	}
	root, ok := decodeObject(body)
	if !ok {
		return nil, malformed(sourceKimi, status)
	}
	windows := kimiRatioWindows(root["usages"])
	if len(windows) == 0 {
		windows = kimiLegacyWindows(root)
	}
	if len(windows) == 0 {
		return nil, malformed(sourceKimi, status)
	}
	return &domain.QuotaSnapshot{Source: sourceKimi, Windows: windows}, nil
}

// kimiRatioWindows lê o formato novo. Entrada que não é objeto, ou sem
// used_ratio numérico, é pulada (um 0 é percentual válido e fica). used_ratio
// (0..1) vira percentual saturado em 0..100; reset_time ausente, nula ou
// inválida deixa ResetAt nil.
func kimiRatioWindows(v any) []domain.QuotaWindow {
	usages, ok := asObject(v)
	if !ok {
		return nil
	}
	var out []domain.QuotaWindow
	for _, spec := range kimiRatioSpecs {
		entry, ok := asObject(usages[spec.key])
		if !ok {
			continue
		}
		ratio, ok := asNumber(entry["used_ratio"])
		if !ok {
			continue
		}
		w := domain.QuotaWindow{
			Kind:     spec.kind,
			Label:    spec.label,
			Duration: spec.duration,
			UsedPct:  pct(ratio * 100),
		}
		if t, ok := parseTimestamp(entry["reset_time"]); ok {
			w.ResetAt = &t
		}
		out = append(out, w)
	}
	return out
}

// kimiLegacyWindows lê o formato antigo: o bloco `usage` (quando objeto) é a
// janela semanal — sem duração, o provedor não informa — seguido de uma
// janela por entrada de limits[] que tenha `detail` (objeto com os números).
func kimiLegacyWindows(root map[string]any) []domain.QuotaWindow {
	var out []domain.QuotaWindow
	if usage, ok := asObject(root["usage"]); ok {
		w := domain.QuotaWindow{Kind: domain.QuotaWindowWeekly, Label: kimiWeeklyLabel}
		w.UsedPct = kimiUsedPercent(asNumberPtr(usage["limit"]), asNumberPtr(usage["used"]), asNumberPtr(usage["remaining"]))
		if t, ok := parseTimestamp(usage["resetTime"]); ok {
			w.ResetAt = &t
		}
		out = append(out, w)
	}

	limits, _ := asArray(root["limits"])
	for _, item := range limits {
		limit, ok := asObject(item)
		if !ok {
			continue
		}
		detail, ok := asObject(limit["detail"])
		if !ok {
			continue
		}
		window, _ := asObject(limit["window"])
		d := kimiWindowDuration(window)
		kind, label := windowKind(d)
		w := domain.QuotaWindow{Kind: kind, Label: label, Duration: d}
		w.UsedPct = kimiUsedPercent(asNumberPtr(detail["limit"]), asNumberPtr(detail["used"]), asNumberPtr(detail["remaining"]))
		if t, ok := parseTimestamp(detail["resetTime"]); ok {
			w.ResetAt = &t
		}
		out = append(out, w)
	}
	return out
}

// kimiWindowDuration é window.duration × timeUnit (minuto, hora ou dia).
// Unidade desconhecida, número ausente ou não positivo → 0.
func kimiWindowDuration(window map[string]any) time.Duration {
	duration, okDuration := asNumber(window["duration"])
	unit, okUnit := asString(window["timeUnit"])
	if !okDuration || !okUnit || duration <= 0 {
		return 0
	}
	var unitSeconds float64
	switch unit {
	case kimiUnitMinute:
		unitSeconds = kimiMinuteSeconds
	case kimiUnitHour:
		unitSeconds = kimiHourSeconds
	case kimiUnitDay:
		unitSeconds = kimiDaySeconds
	default:
		return 0
	}
	return secondsToDuration(duration * unitSeconds)
}

// kimiUsedPercent calcula o percentual do formato antigo: usado/limite; sem
// usado, 100 − resto/limite (usado prevalece quando os dois vêm). Sem limite
// (> 0), ou sem usado e sem resto → nil.
func kimiUsedPercent(total, used, remaining *float64) *float64 {
	if total == nil || *total <= 0 {
		return nil
	}
	if used != nil {
		return pct(*used / *total * 100)
	}
	if remaining != nil {
		return pct(100 - *remaining / *total * 100)
	}
	return nil
}
