package providerquota

import (
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Leitor da Z.ai — GET https://api.z.ai/api/monitor/usage/quota/limit.
//
// Formato de referência: openchamber (providers/zai.ts,
// zhipuai-coding-plan.ts e utils/transformers.ts). Envelope:
//
//	{code, success, msg, data: {level, limits: [{type, unit, number,
//	  percentage, nextResetTime, currentValue, usage, remaining}]}}
//
// O endpoint não é documentado. A sonda sem credencial (2026-12-11) devolve
// HTTP 200 com {"code":1001,"success":false,"msg":...}: a recusa de
// autenticação chega dentro de um corpo 200 e é classificada pelo envelope.
// Qualquer formato desconhecido vira malformed_response — nunca número.
// =============================================================================

const (
	// sourceZai identifica a origem na fotografia e no erro.
	sourceZai = "zai"
	// zaiUsageURL é a URL FIXA da API de uso da Z.ai (constante de wiring;
	// nunca montada a partir de entrada).
	zaiUsageURL = "https://api.z.ai/api/monitor/usage/quota/limit"

	// Tipos aceitos em data.limits[]; os demais são pulados.
	zaiLimitTokens = "TOKENS_LIMIT"
	zaiLimitCredit = "CREDIT_LIMIT"
	zaiLimitTime   = "TIME_LIMIT"

	// Unidades conhecidas de `unit`: 3 = hora, 6 = semana. Qualquer outra
	// unidade não tem duração conhecida (a janela entra com Duration 0).
	zaiUnitHour    = 3
	zaiUnitWeek    = 6
	zaiHourSeconds = 3600
	zaiWeekSeconds = 7 * 24 * 3600
	zaiUnitTokens  = "tokens"
	zaiUnitCredits = "credits"
	zaiCodeOK      = 200 // code do envelope em sucesso

	// A janela TIME_LIMIT (ferramentas MCP) é mensal por definição: a
	// referência fixa 30 dias e ignora o unit/number que o provedor envia.
	zaiMCPToolsLabel    = "MCP Tools"
	zaiMCPToolsDuration = 30 * 24 * time.Hour

	// zaiMsgNoCodingPlan é a mensagem do erro no_plan: o provedor diz que a
	// conta não tem plano de código (resposta real de uma chave válida sem
	// plano: code 500 + "当前用户不存在coding plan"). Texto nosso, para o
	// painel — em PT-BR, sem ecoar o chinês.
	zaiMsgNoCodingPlan = "conta sem plano de código no provedor"
)

// reZaiNoCodingPlan reconhece, na msg do envelope de falha, o caso "conta sem
// plano de código".
var reZaiNoCodingPlan = regexp.MustCompile(`(?i)coding\s+plan`)

// parseZai interpreta a resposta da API de uso da Z.ai:
//
//   - status ≠ 200 → statusError (401/403 = auth_failed; resto provider_error);
//   - corpo 200 com falha no envelope → no_plan (msg "…coding plan": a conta
//     não tem plano de código), auth_failed (códigos 1001–1004, 401, 403) ou
//     provider_error, com a msg sanitizada e curta;
//   - data.level → PlanLabel; data.limits[] → uma janela por TOKENS_LIMIT,
//     CREDIT_LIMIT ou TIME_LIMIT (demais tipos e entradas que não sejam
//     objeto são puladas), na ordem em que o provedor as informa;
//   - nenhuma janela legível → malformed_response.
//
// KeyID, ProviderID e ReadAt ficam zero: quem chama carimba.
func parseZai(status int, body []byte) (*domain.QuotaSnapshot, error) {
	if status != http.StatusOK {
		err := statusError(status, body)
		err.Source = sourceZai
		return nil, err
	}
	root, ok := decodeObject(body)
	if !ok {
		return nil, malformed(sourceZai, status)
	}
	if qerr := zaiEnvelopeError(root, status); qerr != nil {
		return nil, qerr
	}
	data, _ := asObject(root["data"])

	snap := &domain.QuotaSnapshot{Source: sourceZai}
	if level, ok := asString(data["level"]); ok {
		snap.PlanLabel = level
	}
	limits, _ := asArray(data["limits"])
	for _, item := range limits {
		limit, ok := asObject(item)
		if !ok {
			continue
		}
		switch typ, _ := asString(limit["type"]); typ {
		case zaiLimitTokens, zaiLimitCredit:
			snap.Windows = append(snap.Windows, zaiQuotaWindow(limit, typ))
		case zaiLimitTime:
			snap.Windows = append(snap.Windows, zaiMCPToolsWindow(limit))
		}
	}
	if len(snap.Windows) == 0 {
		return nil, malformed(sourceZai, status)
	}
	return snap, nil
}

// zaiEnvelopeError classifica a falha declarada dentro de um corpo 200:
// success:false, ou um code ≠ 200 quando success não veio (o provedor
// informou a falha pelo código, como na referência). Um success:true
// explícito prevalece sobre o código.
//
// Os códigos 1001–1004 são as recusas de credencial da Z.ai (header ausente,
// token inválido, expirado…); 401 e 403 têm o mesmo sentido que na camada
// HTTP. Os demais códigos são erro do provedor. O conjunto é pequeno e
// ajustável na validação ao vivo.
//
// A msg "…coding plan" é um caso próprio, avaliado antes do código: a chave
// autentica, mas a conta não tem plano de código — classe no_plan, com texto
// nosso em PT-BR.
func zaiEnvelopeError(root map[string]any, status int) *domain.QuotaError {
	success, hasSuccess := root["success"].(bool)
	code, hasCode := asNumber(root["code"])
	failed := hasSuccess && !success
	if !hasSuccess && hasCode && code != zaiCodeOK {
		failed = true
	}
	if !failed {
		return nil
	}
	msg, hasMsg := asString(root["msg"])
	if hasMsg && reZaiNoCodingPlan.MatchString(msg) {
		return &domain.QuotaError{Kind: domain.QuotaErrNoPlan, Source: sourceZai, Status: status, Msg: zaiMsgNoCodingPlan}
	}
	qerr := &domain.QuotaError{Kind: domain.QuotaErrProvider, Source: sourceZai, Status: status}
	if hasCode && isZaiAuthCode(code) {
		qerr.Kind = domain.QuotaErrAuthFailed
	}
	qerr.Msg = zaiFailureMsg(msg, code, hasCode)
	return qerr
}

// isZaiAuthCode reporta se o código do envelope é uma recusa de credencial:
// 1001–1004 (header ausente, token inválido, expirado…) e os 401/403, que têm
// o mesmo sentido que na camada HTTP.
func isZaiAuthCode(code float64) bool {
	switch code {
	case 1001, 1002, 1003, 1004, 401, 403:
		return true
	}
	return false
}

// zaiFailureMsg devolve a msg do envelope para o painel, sanitizada
// (whitespace colapsado, truncada) e curta; sem msg utilizável, um texto
// curto com o código.
func zaiFailureMsg(msg string, code float64, hasCode bool) string {
	if msg != "" {
		return routing.SanitizeUpstreamMessage([]byte(msg))
	}
	if !hasCode {
		return "erro da API de uso do provedor"
	}
	return "erro da API de uso do provedor (código " + strconv.FormatFloat(code, 'f', -1, 64) + ")"
}

// zaiQuotaWindow normaliza uma entrada TOKENS_LIMIT ou CREDIT_LIMIT: duração
// por unit × number, percentual informado, renovação e valores (usado, total,
// resto) na unidade do tipo.
func zaiQuotaWindow(limit map[string]any, typ string) domain.QuotaWindow {
	d := zaiWindowDuration(limit["unit"], limit["number"])
	kind, label := windowKind(d)
	w := domain.QuotaWindow{
		Kind:     kind,
		Label:    label,
		Duration: d,
		Unit:     zaiUnitTokens,
	}
	if typ == zaiLimitCredit {
		w.Unit = zaiUnitCredits
	}
	return zaiFillWindow(w, limit)
}

// zaiMCPToolsWindow normaliza a entrada TIME_LIMIT: janela mensal fixa de 30
// dias, rótulo "MCP Tools", sem unidade.
func zaiMCPToolsWindow(limit map[string]any) domain.QuotaWindow {
	w := domain.QuotaWindow{
		Kind:     domain.QuotaWindowMonthly,
		Label:    zaiMCPToolsLabel,
		Duration: zaiMCPToolsDuration,
	}
	return zaiFillWindow(w, limit)
}

// zaiFillWindow preenche os campos que as duas espécies de janela compartilham:
// percentage → UsedPct (0..100), nextResetTime → ResetAt, currentValue/usage/
// remaining → Used/Total/Remaining (cada um só quando numérico).
func zaiFillWindow(w domain.QuotaWindow, limit map[string]any) domain.QuotaWindow {
	w.UsedPct = pctOf(limit["percentage"])
	if t, ok := parseTimestamp(limit["nextResetTime"]); ok {
		w.ResetAt = &t
	}
	w.Used = asNumberPtr(limit["currentValue"])
	w.Total = asNumberPtr(limit["usage"])
	w.Remaining = asNumberPtr(limit["remaining"])
	return w
}

// zaiWindowDuration é unit × number: unidade 3 vale uma hora, 6 vale uma
// semana. Demais unidades, número ausente ou não positivo → 0 (o provedor
// não informou a duração).
func zaiWindowDuration(unitV, numberV any) time.Duration {
	unit, okUnit := asNumber(unitV)
	number, okNumber := asNumber(numberV)
	if !okUnit || !okNumber || number <= 0 {
		return 0
	}
	switch int64(unit) {
	case zaiUnitHour:
		return secondsToDuration(zaiHourSeconds * number)
	case zaiUnitWeek:
		return secondsToDuration(zaiWeekSeconds * number)
	}
	return 0
}
