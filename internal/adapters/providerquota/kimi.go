package providerquota

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Leitor da Kimi — GET https://api.kimi.com/coding/v1/usages.
//
// Formato de referência: openchamber (providers/kimi.ts, utils/formatters.ts)
// e a resposta real do ambiente de integração (2026-12-14):
//
//   - formato novo (planos migrados, capturado em 2026-10-08): usages.limit_5h,
//     usages.limit_7d e usages.limit_month_total, cada um
//     {used_ratio (0..1), reset_time}. O endpoint real devolve o `usages` JUNTO
//     com o formato antigo (usage + limits[] repetem a 5h e a semanal de forma
//     mais grosseira; nem todo plano tem limit_month_total): janelas de
//     `usages` prevalecem por tipo, salvo 5h/semanal zeradas recuperadas do
//     legado positivo da mesma janela temporal (resets a até 2s). O antigo
//     preenche os tipos ausentes, menos semanal zerada em plano novo. Se
//     `usages` não render nenhuma janela, usa-se só o antigo, sem filtragem.
//   - antigo: usage {limit, used, remaining, resetTime} (janela semanal) e
//     limits[] com window {duration, timeUnit} + detail {limit, used,
//     remaining, resetTime}.
//   - vazio: `{}` (HTTP 200) é o que o endpoint devolve para uma chave sem
//     plano de código — o provedor respondeu, mas não tinha janela. Vira o
//     erro no_plan com mensagem própria, não malformed_response: o formato é
//     reconhecido, não é defeito do leitor, e é o caso positivo "sem plano"
//     que autoriza tirar a chave do pool.
//   - erro dentro de um 200: {"error": {"message", "type"}} ou {"error":
//     "texto"} (o formato de erro da API, que hoje chega com 401/403 — sonda
//     sem credencial de 2026-12-11 — mas pode vir com 200).
//
// Formato desconhecido continua sendo malformed_response — nunca número.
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

	// kimiMsgEmptyPayload é a mensagem do erro de payload vazio: o provedor
	// não mandou mensagem nenhuma, o texto é nosso — e vai para o painel, por
	// isso em PT-BR.
	kimiMsgEmptyPayload = "resposta vazia do provedor (conta sem plano de código)"
)

// reKimiAuthError casa o vocabulário de credencial no erro entregue no corpo
// (message, type ou code): recusa de chave/permissão/sessão/token →
// auth_failed. "token" só conta qualificado (expirado, inválido…): "token
// quota exceeded" é erro do provedor, não da chave.
var reKimiAuthError = regexp.MustCompile(`authentic|authoriz|permission|forbidden|api[ _-]?key|credential|logged[ _-]?in|login|` +
	`token[ _-]?(expired|invalid|revoked|inactive)|(invalid|expired|revoked|inactive)[ _-]?token`)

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
//   - corpo 200 com {"error": …} → auth_failed (credencial/permissão) ou
//     provider_error, com a mensagem do provedor sanitizada;
//   - janelas novas primeiro; 5h/semanal nova zerada cede ao legado positivo
//     somente com resets presentes e equivalentes (até 2s); o formato antigo
//     (`usage` + `limits[]`) preenche os demais tipos ausentes, exceto semanal
//     legada zerada; sem nenhuma janela nova, o legado é preservado integralmente;
//   - sem janela com payload vazio ({}, ou usage/limits/usages todos nulos
//     ou vazios) → no_plan "resposta vazia do provedor";
//   - sem janela com conteúdo que não se reconhece → malformed_response.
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
	if qerr := kimiBodyError(root, status); qerr != nil {
		return nil, qerr
	}
	windows := kimiMergedWindows(root)
	if len(windows) == 0 {
		if kimiEmptyUsage(root) {
			return nil, &domain.QuotaError{
				Kind: domain.QuotaErrNoPlan, Source: sourceKimi, Status: status, Msg: kimiMsgEmptyPayload,
			}
		}
		return nil, malformed(sourceKimi, status)
	}
	return &domain.QuotaSnapshot{Source: sourceKimi, Windows: windows}, nil
}

// kimiMergedWindows reconcilia os formatos novo e antigo. Uma resposta sem
// nenhuma janela nova permanece puramente legada, inclusive com zeros e
// duplicatas. Havendo janelas novas, elas prevalecem, com duas exceções:
//   - uma janela nova de 5h ou semanal com 0% é substituída inteira pela
//     primeira janela legada positiva do mesmo tipo cujo reset esteja a no
//     máximo 2 segundos do reset novo; resets ausentes ou divergentes não
//     autorizam a troca;
//   - o formato antigo preenche tipos ausentes, exceto uma semanal legada com
//     0%, que é placeholder de plano novo e não vira janela.
func kimiMergedWindows(root map[string]any) []domain.QuotaWindow {
	windows := kimiRatioWindows(root["usages"])
	legacy := kimiLegacyWindows(root)
	if len(windows) == 0 {
		return legacy
	}

	seen := make(map[domain.QuotaWindowKind]struct{}, len(windows)+len(legacy))
	for i := range windows {
		windows[i] = kimiReconcileZero(windows[i], legacy)
		seen[windows[i].Kind] = struct{}{}
	}
	for _, candidate := range legacy {
		if _, exists := seen[candidate.Kind]; exists {
			continue
		}
		if candidate.Kind == domain.QuotaWindowWeekly && candidate.UsedPct != nil && *candidate.UsedPct == 0 {
			continue
		}
		windows = append(windows, candidate)
		seen[candidate.Kind] = struct{}{}
	}
	return windows
}

// kimiReconcileZero recupera o contador legado quando o formato novo zera uma
// janela que o formato antigo identifica como a mesma janela com consumo real.
// A janela legada é usada inteira para não misturar percentual e renovação de
// origens diferentes. Mensal e outros tipos nunca entram nesta correção.
func kimiReconcileZero(window domain.QuotaWindow, legacy []domain.QuotaWindow) domain.QuotaWindow {
	if window.Kind != domain.QuotaWindow5h && window.Kind != domain.QuotaWindowWeekly {
		return window
	}
	if window.UsedPct == nil || *window.UsedPct != 0 || window.ResetAt == nil {
		return window
	}
	for _, candidate := range legacy {
		if candidate.Kind != window.Kind || candidate.UsedPct == nil || *candidate.UsedPct <= 0 || candidate.ResetAt == nil {
			continue
		}
		delta := window.ResetAt.Sub(*candidate.ResetAt)
		if delta < 0 {
			delta = -delta
		}
		if delta <= 2*time.Second {
			return candidate
		}
	}
	return window
}

// kimiBodyError classifica um objeto de erro entregue dentro de um HTTP 200.
// A mensagem vem de error.message (ou do próprio error, quando é texto; ou do
// objeto compacto, sem message) e vai sanitizada e curta. Vocabulário de
// credencial/permissão em message, type ou code → auth_failed; qualquer outro
// erro do provedor → provider_error.
func kimiBodyError(root map[string]any, status int) *domain.QuotaError {
	raw, exists := root["error"]
	if !exists || raw == nil {
		return nil
	}
	kind := domain.QuotaErrProvider
	msg := kimiErrorMessage(raw)
	if kimiIsAuthError(raw, msg) {
		kind = domain.QuotaErrAuthFailed
	}
	return &domain.QuotaError{Kind: kind, Source: sourceKimi, Status: status, Msg: msg}
}

// kimiErrorMessage extrai a mensagem do campo error (sanitizada e curta);
// sem mensagem utilizável, um texto curto genérico.
func kimiErrorMessage(raw any) string {
	switch e := raw.(type) {
	case string:
		if s, ok := asString(e); ok {
			return routing.SanitizeUpstreamMessage([]byte(s))
		}
	case map[string]any:
		if s, ok := asString(e["message"]); ok {
			return routing.SanitizeUpstreamMessage([]byte(s))
		}
		if b, err := json.Marshal(e); err == nil {
			return routing.SanitizeUpstreamMessage(b)
		}
	}
	return "erro da API de uso do provedor"
}

// kimiIsAuthError reporta se o campo error fala de credencial/permissão —
// pela mensagem, pelo type ou pelo code.
func kimiIsAuthError(raw any, msg string) bool {
	text := msg
	if obj, ok := asObject(raw); ok {
		for _, key := range []string{"type", "code"} {
			if s, ok := asString(obj[key]); ok {
				text += " " + s
			}
		}
	}
	return reKimiAuthError.MatchString(strings.ToLower(text))
}

// kimiEmptyUsage reporta um corpo 200 sem dado de uso algum: os campos
// conhecidos (usage, limits, usages) ausentes, nulos ou vazios — objeto sem
// chave ou só com valores nulos, lista vazia. É o que o endpoint devolve para
// uma chave sem plano de código. Conteúdo que existe mas não se lê (nome de
// campo desconhecido) não é vazio: é formato não reconhecido.
func kimiEmptyUsage(root map[string]any) bool {
	for _, key := range []string{"usage", "limits", "usages"} {
		if !isEmptyValue(root[key]) {
			return false
		}
	}
	return true
}

// isEmptyValue reporta ausência de dado: nulo, objeto vazio ou só com valores
// nulos, lista vazia.
func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case map[string]any:
		for _, item := range x {
			if item != nil {
				return false
			}
		}
		return true
	case []any:
		return len(x) == 0
	}
	return false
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

// kimiLegacyWindows lê o formato antigo: o bloco `usage` (quando objeto com
// algum campo conhecido — um bloco vazio não é janela) é a janela semanal, sem
// duração porque o provedor não informa, seguido de uma janela por entrada de
// limits[] que tenha `detail` (objeto com os números).
func kimiLegacyWindows(root map[string]any) []domain.QuotaWindow {
	var out []domain.QuotaWindow
	if usage, ok := asObject(root["usage"]); ok && hasKimiUsageFields(usage) {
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

// kimiUsageFields são os campos do bloco semanal `usage` do formato antigo.
var kimiUsageFields = []string{"limit", "used", "remaining", "resetTime"}

// hasKimiUsageFields reporta se o bloco `usage` traz algum campo conhecido
// (presente e não nulo).
func hasKimiUsageFields(usage map[string]any) bool {
	for _, key := range kimiUsageFields {
		if v, exists := usage[key]; exists && v != nil {
			return true
		}
	}
	return false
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
