package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// KeyTester — testa chaves de provedores fazendo um /chat/completions real
// com max_tokens=1 e atualizando o status da chave conforme a resposta.
//
// Funcionalmente distinto do auto-disable do routing engine:
//   - Routing engine: acionado em tráfego real, CAS no status, integra LRU.
//   - KeyTester: acionado por admin (UI), autoritativo (atualiza qualquer
//     status), sem efeito colateral no LRU.
//
// Mapeamento de resposta do provedor → ação:
//
//	200 (chat OK)        → enabled (reativa, zera contadores)
//	                      EXCETO quando a leitura NOVA da cota diz que a conta
//	                      não tem plano de código (no_plan, #60) → NÃO ativa:
//	                      auto_disabled + no_plan, sem data de retorno
//	401 (auth)           → auto_disabled + auth_failed (sem disabled_until)
//	403 (auth)           → auto_disabled + auth_failed (sem disabled_until)
//	                      EXCETO quando o corpo indica limite concorrente
//	                      transitório (routing.IsConcurrencyRefusal — ex.: Kimi
//	                      "concurrent request limit") → NÃO muda status, apenas
//	                      reporta (issue #33; para 403 e 429, issue #66)
//	429 (rate/quota)     → auto_disabled + quota_exceeded + disabled_until
//	                      (Retry-After: N ou fallback 1h; corrigida em
//	                      segundo plano pela leitura da cota real, RF-15)
//	                      EXCETO recusa de concorrência → NÃO muda status (#66)
//	                      EXCETO cota MENSAL da assinatura (#72, Kimi "monthly
//	                      usage limit") com data de renovação do plano na chave
//	                      → quota_monthly + disabled_until = próxima renovação
//	                      do plano (sem correção pela leitura, que não vê essa
//	                      janela); sem a data, como hoje, e a dica gravada é o
//	                      marcador de que falta a renovação (aviso no cartão)
//	5xx, timeout, rede   → NÃO muda status (infra do provedor, não da chave)
//	outros 4xx           → NÃO muda status (reporta só)
//
// Segurança:
//   - DecryptedValue NUNCA entra em log; apenas key_id, provider_slug, status.
//   - Body do provedor é sanitizado (truncado, sem newline) antes de expor.
//   - Authorization é sobrescrito — nunca repassamos o token sk-aipp-... do admin.
// =============================================================================

// TestResult é o resultado de um teste individual de chave.
type TestResult struct {
	KeyID        int64  `json:"key_id"`
	Label        string `json:"label"`
	ProviderSlug string `json:"provider_slug,omitempty"`
	OK           bool   `json:"ok"`
	StatusCode   int    `json:"status_code,omitempty"`
	LatencyMs    int64  `json:"latency_ms,omitempty"`
	Message      string `json:"message"`
	NewStatus    string `json:"new_status,omitempty"` // vazio se não mudou
	ErrorHint    string `json:"error_hint,omitempty"` // trecho sanitizado do body
}

// testAllResponse é o envelope retornado por POST /api/web/admin/keys/test-all.
type testAllResponse struct {
	Results []TestResult `json:"results"`
	Summary struct {
		Total  int `json:"total"`
		OK     int `json:"ok"`
		Failed int `json:"failed"`
	} `json:"summary"`
}

// keyTesterImpl implementa o teste de chaves. Cada método é nil-safe para os
// campos opcionais (decryptor, upstreamClient) — handlers checam antes de chamar.
type keyTesterImpl struct {
	app *App
}

// teste de chave: limite de bytes lidos do body do provedor (defesa DoS).
const providerBodyMaxBytes = 8 * 1024

// teste de chave: timeout total por chamada ao provedor (covers DNS+TLS+request).
const testKeyTimeout = 15 * time.Second

// teste de chave: concorrência máxima para "test-all" (evita saturar provedores).
const testAllConcurrency = 5

// reRetryAfterInline captura "retry-after": N em JSON ou header do provedor.
// Regex simplificada (para uso inline no KeyTester — não substitui o parser
// completo do routing engine, que tem mais formatos).
var reRetryAfterInline = regexp.MustCompile(`(?i)retry[-_ ]?after["']?\s*[:=]\s*"?(\d+)`)

// disabledUntilSourcePlanRenewal é o valor de audit_log.metadata.disabled_until_source
// quando a data de desativação veio da renovação do plano (cota mensal da
// assinatura, #72) — o mesmo vocabulário do auto-disable do routing.
const disabledUntilSourcePlanRenewal = "plan_renewal"

// handleAdminTestKey testa UMA chave e atualiza seu status.
//
// Rotas: POST /api/web/admin/keys/{id}/test.
// Autenticação: withAdminAuth (session + CSRF + role=admin).
func (a *App) handleAdminTestKey(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r.Context())
	if sess == nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthenticated", "session required")
		return
	}
	if a.decryptor == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "not_configured",
			"key decryptor not configured (set KEK_PATH or DEV_MODE)")
		return
	}
	if a.upstreamClient == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "not_configured",
			"upstream HTTP client not configured")
		return
	}
	id := pathKeyID(r.URL.Path)
	if id <= 0 {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid key id")
		return
	}

	kt := &keyTesterImpl{app: a}
	res, err := kt.testKey(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(id), &sess.UserID)
	if err != nil {
		if errors.Is(err, postgres.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "not_found", "key not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "internal", "test failed")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleAdminTestAllKeys testa TODAS as chaves da org em paralelo e atualiza
// seus status individualmente. Concorrência limitada por testAllConcurrency.
//
// Rotas: POST /api/web/admin/keys/test-all.
// Autenticação: withAdminAuth (session + CSRF + role=admin).
func (a *App) handleAdminTestAllKeys(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r.Context())
	if sess == nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthenticated", "session required")
		return
	}
	if a.decryptor == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "not_configured",
			"key decryptor not configured (set KEK_PATH or DEV_MODE)")
		return
	}
	if a.upstreamClient == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "not_configured",
			"upstream HTTP client not configured")
		return
	}

	// Lista todas as chaves da org.
	keys, err := a.keyRepo.ListAll(r.Context(), domain.OrganizationID(sess.OrgID))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "could not list keys")
		return
	}

	// Context derivado com timeout folgado: cada teste tem 15s, mas o test-all
	// como um todo pode levar até (n/5)*15s + overhead. Para 20 chaves → 60s.
	// Usamos 5min hard cap para evitar requests pendurados.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	kt := &keyTesterImpl{app: a}
	results := make([]TestResult, len(keys))

	sem := make(chan struct{}, testAllConcurrency)
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Add(1)
		go func(idx int, keyID domain.ID) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Cada teste roda com seu próprio sub-context (timeout individual).
			res, err := kt.testKey(ctx, domain.OrganizationID(sess.OrgID), keyID, &sess.UserID)
			if err != nil || res == nil {
				results[idx] = TestResult{
					KeyID:   int64(keyID),
					OK:      false,
					Message: "erro interno ao testar",
				}
				return
			}
			results[idx] = *res
		}(i, k.ID)
	}
	wg.Wait()

	// Resumo.
	var ok, failed int
	for _, res := range results {
		if res.OK {
			ok++
		} else {
			failed++
		}
	}
	var resp testAllResponse
	resp.Results = results
	resp.Summary.Total = len(results)
	resp.Summary.OK = ok
	resp.Summary.Failed = failed
	writeJSON(w, http.StatusOK, resp)
}

// testKey executa um teste individual e persiste o novo status.
// actorUserID identifica o admin que disparou o teste (auditoria, issue #19);
// pode ser nil (ação de sistema).
// Retorna ErrNotFound (postgres) se a chave não existe na org.
func (kt *keyTesterImpl) testKey(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, actorUserID *int64) (*TestResult, error) {
	app := kt.app

	// 1. Carrega chave.
	k, err := app.keyRepo.GetByID(ctx, orgID, keyID)
	if err != nil {
		return nil, err
	}

	// 2. Carrega provider (para BaseURL + User-Agent global).
	prov, err := app.providerRepo.GetByID(ctx, orgID, k.ProviderID)
	if err != nil {
		return nil, fmt.Errorf("load provider: %w", err)
	}

	// 3. Resolve slug do provider para o result (best-effort, não bloqueante).
	providerSlug := prov.Slug

	// 4. Decifra o valor da chave.
	decrypted, err := app.decryptor.Decrypt(ctx, *k)
	if err != nil {
		return &TestResult{
			KeyID:        int64(k.ID),
			Label:        k.Label,
			ProviderSlug: providerSlug,
			OK:           false,
			Message:      "erro interno: falha ao decifrar a chave",
		}, nil
	}
	// Zeroiza o plaintext o quanto antes (defesa em profundidade).
	defer wipeBytes(decrypted)

	// 5. Busca um modelo ativo deste provider (necessário para o body do /chat).
	modelName, modelErr := kt.firstActiveModelName(ctx, orgID, k.ProviderID)
	if modelErr != nil {
		// Sem modelo ativo: não chama o provedor; reporta e NÃO muda status.
		return &TestResult{
			KeyID:        int64(k.ID),
			Label:        k.Label,
			ProviderSlug: providerSlug,
			OK:           false,
			Message:      "nenhum modelo ativo para este provedor; cadastre um modelo antes de testar",
		}, nil
	}

	// 6. Monta body do /chat/completions.
	body, err := buildTestChatBody(modelName)
	if err != nil {
		return nil, fmt.Errorf("build test body: %w", err)
	}

	// 7. Monta request ao provedor.
	targetURL := strings.TrimRight(prov.BaseURL, "/") + "/chat/completions"
	// #nosec G704 -- targetURL é construído do BaseURL cadastrado (validado por
	// domain.ValidateProviderURL no admin path). Não há taint flow do request.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Authorization", "Bearer "+string(decrypted))
	// User-Agent override: provider global OU por chave.
	ua := prov.UserAgentGlobal
	if k.UserAgentOverride != nil && *k.UserAgentOverride != "" {
		ua = k.UserAgentOverride
	}
	if ua != nil && *ua != "" {
		req.Header.Set("User-Agent", *ua)
	}

	// 8. Timeout individual (sub-context).
	reqCtx, cancel := context.WithTimeout(ctx, testKeyTimeout)
	defer cancel()
	req = req.WithContext(reqCtx)

	// 9. Envia.
	start := time.Now()
	resp, err := app.upstreamClient.Do(req) // #nosec G704 -- targetURL vem do BaseURL cadastrado (validado por domain.ValidateProviderURL no admin path); sem taint do request do cliente.
	latency := time.Since(start)
	if err != nil {
		// Erro de rede/DNS/timeout → infra do provedor, NÃO muda status.
		msg := "falha de rede ao contatar provedor"
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			msg = "timeout ao contatar provedor"
		}
		return &TestResult{
			KeyID:        int64(k.ID),
			Label:        k.Label,
			ProviderSlug: providerSlug,
			OK:           false,
			LatencyMs:    latency.Milliseconds(),
			Message:      msg + " (" + latency.Truncate(time.Millisecond).String() + ")",
		}, nil
	}
	defer resp.Body.Close()

	// 10. Lê body (limitado, sanitizado).
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, providerBodyMaxBytes+1))
	hint := sanitizeHint(respBody)

	// 11. Decide ação conforme status code.
	result := TestResult{
		KeyID:        int64(k.ID),
		Label:        k.Label,
		ProviderSlug: providerSlug,
		StatusCode:   resp.StatusCode,
		LatencyMs:    latency.Milliseconds(),
		ErrorHint:    hint,
	}

	newStatus, reason, disabledUntil, persist := decideTestAction(providerSlug, resp.StatusCode, resp.Header, respBody, k.PlanRenewalDate)
	// Guarda do plano (#60): a sonda de chat continua como está, mas um
	// resultado que ATIVARIA a chave (200) exige plano de código ativo. A cota
	// é lida SÓ nesse caso, com force=true; qualquer outro resultado da
	// leitura — rede, provedor, formato, sem leitor, sem serviço — deixa o
	// teste se comportar como hoje. Vale para o teste individual e para o
	// test-all, que passam por aqui.
	var quotaErr error
	if persist && newStatus == string(domain.KeyStatusEnabled) {
		quotaErr = freshQuotaError(ctx, app.keyQuotaService, orgID, k.ID)
	}
	action := applyNoPlanGuard(newStatus, reason, disabledUntil, persist, quotaErr)
	newStatus, reason, disabledUntil, persist = action.newStatus, action.reason, action.until, action.persist
	noPlan := action.blocked
	if noPlan {
		hint = action.hint // a dica é a falta de plano, não o corpo do chat
	}
	layer, _ := routing.ClassifyLimitLayer(providerSlug, resp.StatusCode, string(respBody))
	// Cota mensal da assinatura sem a data de renovação do plano (#72): a data
	// gravada é a provisória de sempre (Retry-After/1h) e a dica registra que
	// falta a âncora — é ela que liga o aviso do cartão no painel. Com a data,
	// o motivo já é quota_monthly e nada há o que avisar.
	if monthlyNoRenewal(reason, layer, k.PlanRenewalDate) {
		hint = domain.HintMonthlyNoRenewal
	}
	switch {
	case !persist:
		// Erro de infra (5xx), recusa de concorrência (403/429) ou 4xx não
		// mapeado → não mexe no status.
		result.OK = false
		result.NewStatus = ""
		result.Message = formatNotPersistedMessage(providerSlug, resp.StatusCode, respBody, latency, hint)
	case newStatus == string(domain.KeyStatusEnabled):
		// 200 OK → reativa.
		if err := app.keyRepo.ApplyTestStatus(ctx, orgID, k.ID, true, "", nil, nil); err != nil {
			result.OK = false
			result.Message = "OK do provedor mas erro ao atualizar status: " + err.Error()
			return &result, nil
		}
		// Auditoria da transição (issue #19, RF-03). Best-effort.
		kt.auditTestTransition(ctx, orgID, k.ID, actorUserID, "provider_key.test_enable",
			resp.StatusCode, "", "", latency, nil)
		result.OK = true
		result.NewStatus = string(domain.KeyStatusEnabled)
		result.Message = fmt.Sprintf("OK · %dms", latency.Milliseconds())
		result.ErrorHint = ""
	case newStatus == string(domain.KeyStatusAutoDisabled):
		// 401/403/429 → desativa; 200 + no_plan (#60) → mantém desativada.
		if err := app.keyRepo.ApplyTestStatus(ctx, orgID, k.ID, false, reason, disabledUntil, &hint); err != nil {
			result.OK = false
			result.Message = "Falha do provedor mas erro ao atualizar status: " + err.Error()
			return &result, nil
		}
		if noPlan {
			// A sonda respondeu 200, mas a conta não tem plano de código: a
			// chave NÃO é ativada — fica auto_disabled + no_plan, sem data.
			kt.auditTestTransition(ctx, orgID, k.ID, actorUserID, "provider_key.test_disable",
				resp.StatusCode, "", hint, latency,
				map[string]any{"reason": string(domain.ReasonNoPlan), "trigger": triggerQuotaRead})
			result.Message = action.message
			result.ErrorHint = ""
		} else {
			// Auditoria da transição com a camada do limite + mensagem upstream
			// sanitizada (issue #19, RF-03). Best-effort. No mensal ancorado
			// (#72), o evento leva também o motivo e a fonte da data.
			kt.auditTestTransition(ctx, orgID, k.ID, actorUserID, "provider_key.test_disable",
				resp.StatusCode, layer, hint, latency, testDisableAuditExtra(reason, disabledUntil))
			// Desbloqueio pela leitura (RF-15): no 429 a data recém-gravada é
			// provisória (Retry-After ou fallback de 1h); a leitura da cota real
			// pode corrigi-la em segundo plano — mesmo corretor do auto-disable.
			// O mensal ancorado não passa por aqui (scheduleQuotaUnlock só
			// agenda quota_exceeded): a leitura não vê a cota mensal.
			kt.scheduleQuotaUnlock(ctx, orgID, k.ID, reason, disabledUntil, layer)
			result.Message = formatDisabledMessage(resp.StatusCode, reason, disabledUntil, latency)
		}
		result.OK = false
		result.NewStatus = string(domain.KeyStatusAutoDisabled)
	}

	// Log estruturado: apenas key_id, provider, status. NUNCA decrypted/auth.
	slog.Info("key test",
		"key_id", k.ID,
		"provider", providerSlug,
		"status_code", resp.StatusCode,
		"latency_ms", latency.Milliseconds(),
		"new_status", result.NewStatus,
	)
	return &result, nil
}

// auditTestTransition registra a transição aplicada pelo teste de chave no
// audit_log (issue #19, RF-03). Best-effort: falhas são silenciosas — a
// auditoria não pode derrubar o teste já persistido. errorMessage DEVE vir
// sanitizado (sanitizeHint/SanitizeUpstreamMessage) — nunca contém a chave.
// extra, quando não-nil, acrescenta campos ao metadata (ex.: reason/trigger
// da guarda do plano, #60); nil mantém o payload de sempre.
func (kt *keyTesterImpl) auditTestTransition(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	actorUserID *int64,
	action string,
	statusCode int,
	limitLayer string,
	errorMessage string,
	latency time.Duration,
	extra map[string]any,
) {
	app := kt.app
	if app.auditRepo == nil {
		return
	}
	kid := int64(keyID)
	meta := map[string]any{
		"status_code": statusCode,
		"latency_ms":  latency.Milliseconds(),
	}
	for k, v := range extra {
		meta[k] = v
	}
	if limitLayer != "" {
		meta["limit_layer"] = limitLayer
	}
	if errorMessage != "" {
		meta["error_message"] = errorMessage
	}
	_ = app.auditRepo.Append(ctx, postgres.AuditEntry{
		OrganizationID: int64(orgID),
		ActorUserID:    actorUserID,
		Action:         action,
		EntityType:     "provider_key",
		EntityID:       &kid,
		Metadata:       meta,
	})
}

// scheduleQuotaUnlock dispara, sem esperar, a correção da data de desbloqueio
// pela leitura da cota real (RF-15). Só há o que corrigir numa desativação
// por cota com data (429 → quota_exceeded); auth (401/403) não tem data, e o
// mensal ancorado (#72, quota_monthly) tem a data certa por construção — a
// leitura não enxerga essa janela.
// Nil-safe: sem corretor injetado, nada acontece — a data provisória fica.
func (kt *keyTesterImpl) scheduleQuotaUnlock(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	reason domain.KeyDisabledReason,
	disabledUntil *time.Time,
	layer string,
) {
	if kt.app.quotaUnlock == nil || disabledUntil == nil || reason != domain.ReasonQuotaExceeded {
		return
	}
	kt.app.quotaUnlock.Schedule(ctx, orgID, keyID, *disabledUntil, reason, layer)
}

// monthlyNoRenewal diz se a recusa foi a cota MENSAL da assinatura e a chave
// não tem data de renovação do plano (#72): a data gravada é a provisória de
// sempre (Retry-After/1h, motivo quota_exceeded) e a dica deve registrar a
// falta da âncora. Com a data, o motivo é quota_monthly e não há o que avisar.
func monthlyNoRenewal(reason domain.KeyDisabledReason, layer string, planRenewalDate *time.Time) bool {
	return reason == domain.ReasonQuotaExceeded && layer == routing.LimitLayerMonthly && planRenewalDate == nil
}

// testDisableAuditExtra acrescenta ao evento provider_key.test_disable o que
// só o mensal ancorado (#72) precisa deixar explícito: o motivo novo e a
// FONTE da data (a renovação do plano — a leitura de cota não a corrige).
// Os demais casos mantêm o payload de sempre (nil).
func testDisableAuditExtra(reason domain.KeyDisabledReason, disabledUntil *time.Time) map[string]any {
	if reason != domain.ReasonQuotaMonthly || disabledUntil == nil {
		return nil
	}
	return map[string]any{
		"reason":                string(reason),
		"disabled_until":        disabledUntil.UTC().Format(time.RFC3339),
		"disabled_until_source": disabledUntilSourcePlanRenewal,
	}
}

// firstActiveModelName retorna o nome do primeiro modelo ativo do provider.
// Necessário porque o body do /chat/completions exige um campo "model" válido.
func (kt *keyTesterImpl) firstActiveModelName(ctx context.Context, orgID domain.OrganizationID, providerID domain.ID) (string, error) {
	// Query direta no pool — evita adicionar método ao ModelRepo só para isto.
	row := kt.app.pool.QueryRow(ctx, `
		SELECT name FROM models
		WHERE organization_id = $1 AND provider_id = $2 AND is_active = true
		ORDER BY name LIMIT 1`, int64(orgID), int64(providerID))
	var name string
	if err := row.Scan(&name); err != nil {
		return "", fmt.Errorf("no active model: %w", err)
	}
	return name, nil
}

// buildTestChatBody monta o body JSON para um /chat/completions mínimo.
// max_tokens=1 para minimizar consumo de tokens do cliente.
// "temperature" é omitido de propósito: o provedor aplica o default dele —
// modelos de coding do Kimi só aceitam temperature=1 e rejeitam 0 com 400.
func buildTestChatBody(model string) ([]byte, error) {
	body := map[string]any{
		"model":      model,
		"max_tokens": 1,
		"stream":     false,
		"messages": []map[string]string{
			{"role": "user", "content": "ping"},
		},
	}
	return json.Marshal(body)
}

// decideTestAction mapeia o status code do provedor para a ação de status da chave.
// Retorna:
//   - newStatus: "enabled" | "auto_disabled" | ""
//   - reason: domain.KeyDisabledReason (vazio se newStatus="")
//   - disabledUntil: data de reativação (apenas para 429/quota)
//   - persist: true se deve aplicar a transição (false para 5xx/4xx não mapeados)
//
// Mapa resposta→ação: 200 → enabled; 401 → auth_failed; 403 → auth_failed
// EXCETO recusa de concorrência (routing.IsConcurrencyRefusal, issue #33/#66)
// → não altera status, apenas reporta; 429 → quota_exceeded + disabled_until
// (Retry-After ou fallback 1h) EXCETO recusa de concorrência → não altera
// status, e EXCETO cota mensal da assinatura (#72: texto "monthly usage
// limit") com data de renovação do plano → quota_monthly + próxima renovação;
// 5xx e demais 4xx → não persiste.
//
// providerSlug alimenta o detector (regras por provedor, ex.: código 1302 da
// Z.ai em 429). planRenewalDate é a data de renovação do plano cadastrada na
// chave (nil = não preenchida) — só usada no 429 mensal.
func decideTestAction(providerSlug string, statusCode int, header http.Header, body []byte, planRenewalDate *time.Time) (newStatus string, reason domain.KeyDisabledReason, disabledUntil *time.Time, persist bool) {
	// Limite concorrente transitório (403 ou 429): o provedor pede que as
	// requisições em curso terminem — isso não diz nada sobre a validade da
	// chave. Decisão (#33, estendida a 429 na #66): NÃO altera o status.
	if routing.IsConcurrencyRefusal(providerSlug, statusCode, body) {
		return "", "", nil, false
	}
	switch {
	case statusCode == http.StatusOK:
		return string(domain.KeyStatusEnabled), "", nil, true
	case statusCode == http.StatusUnauthorized:
		// Auth falhou — não há quando reativar (chave inválida até correção).
		return string(domain.KeyStatusAutoDisabled), domain.ReasonAuthFailed, nil, true
	case statusCode == http.StatusForbidden:
		// Auth falhou — não há quando reativar (chave inválida até correção).
		return string(domain.KeyStatusAutoDisabled), domain.ReasonAuthFailed, nil, true
	case statusCode == http.StatusTooManyRequests:
		// 429 = rate limit, cota de janela ou cota mensal da assinatura.
		// Mensal com data de renovação do plano (#72): a leitura de cota não
		// vê essa janela, então a data de retorno é a próxima renovação do
		// plano — sem Retry-After (que não diz respeito ao ciclo mensal).
		if layer, _ := routing.ClassifyLimitLayer(providerSlug, statusCode, string(body)); layer == routing.LimitLayerMonthly && planRenewalDate != nil {
			until := domain.NextPlanRenewal(*planRenewalDate, time.Now())
			return string(domain.KeyStatusAutoDisabled), domain.ReasonQuotaMonthly, &until, true
		}
		// Tenta Retry-After do header (padrão HTTP); fallback para regex no body.
		until := parseRetryAfter(header, body)
		if until == nil {
			// Fallback conservador: 1h. Em Cohen com a semântica de quota, o
			// admin pode reativar manualmente quando souber que liberou.
			t := time.Now().Add(1 * time.Hour)
			until = &t
		}
		reason := domain.ReasonQuotaExceeded
		return string(domain.KeyStatusAutoDisabled), reason, until, true
	default:
		// 5xx, outros 4xx → não muda status.
		return "", "", nil, false
	}
}

// parseRetryAfter extrai disabled_until a partir de:
//  1. Header "Retry-After: N" (segundos) — padrão HTTP.
//  2. Regex inline no body ("retry-after": N em JSON).
//
// Retorna nil se não conseguir extrair (caller decide fallback).
func parseRetryAfter(header http.Header, body []byte) *time.Time {
	// 1. Header HTTP padrão.
	if ra := header.Get("Retry-After"); ra != "" {
		// Pode ser delta-seconds ou HTTP-date. Tentamos segundos primeiro.
		if n, err := strconv.Atoi(ra); err == nil && n > 0 && n < 86400*7 {
			t := time.Now().Add(time.Duration(n) * time.Second)
			return &t
		}
		// HTTP-date.
		if t, err := http.ParseTime(ra); err == nil {
			return &t
		}
	}
	// 2. Regex inline no body (provider colocou em JSON em vez de header).
	if m := reRetryAfterInline.FindStringSubmatch(string(body)); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n < 86400*7 {
			t := time.Now().Add(time.Duration(n) * time.Second)
			return &t
		}
	}
	return nil
}

// sanitizeHint extrai um trecho curto (≤200 chars) e sanitizado do body do
// provedor para fins de UI/auditoria. Delega para o helper ÚNICO compartilhado
// do routing (issue #19) — mesmo comportamento em todos os caminhos.
func sanitizeHint(body []byte) string {
	return routing.SanitizeUpstreamMessage(body)
}

// formatProviderMessage constroi a mensagem de erro exibida na UI para casos
// onde o status NÃO foi persistido (5xx, 4xx não mapeados).
func formatProviderMessage(statusCode int, latency time.Duration, hint string) string {
	msg := fmt.Sprintf("HTTP %d · %dms", statusCode, latency.Milliseconds())
	if statusCode >= 500 {
		msg = "erro do provedor (HTTP " + strconv.Itoa(statusCode) + ") · " + strconv.FormatInt(latency.Milliseconds(), 10) + "ms"
	}
	if hint != "" {
		msg += " · " + hint
	}
	return msg
}

// formatNotPersistedMessage escolhe a mensagem da UI para o resultado que NÃO
// altera o status: a dedicada de limite concorrente transitório quando o
// detector casa (403 ou 429 — issue #33/#66), senão a mensagem genérica do
// provedor (5xx, 4xx não mapeado).
func formatNotPersistedMessage(providerSlug string, statusCode int, respBody []byte, latency time.Duration, hint string) string {
	if routing.IsConcurrencyRefusal(providerSlug, statusCode, respBody) {
		return formatTransientLimitMessage(statusCode, latency)
	}
	return formatProviderMessage(statusCode, latency, hint)
}

// formatTransientLimitMessage constrói a mensagem exibida quando o provedor
// recusa por limite concorrente transitório (403 ou 429 — issue #33, #66): a
// chave segue válida e o status NÃO foi alterado — apenas reporta para tentar
// de novo.
func formatTransientLimitMessage(statusCode int, latency time.Duration) string {
	return fmt.Sprintf("limite concorrente transitório (%d) · status não alterado · %dms", statusCode, latency.Milliseconds())
}

// formatDisabledMessage constroi a mensagem exibida quando a chave foi
// desativada (401/403/429). No 429, a cota mensal da assinatura (#72) tem
// cabeçalho próprio — é a única recusa cujo retorno é a renovação do plano.
func formatDisabledMessage(statusCode int, reason domain.KeyDisabledReason, disabledUntil *time.Time, latency time.Duration) string {
	var head string
	switch statusCode {
	case http.StatusUnauthorized:
		head = "Auth inválida (401)"
	case http.StatusForbidden:
		head = "Auth proibida (403)"
	case http.StatusTooManyRequests:
		head = "Sem cota / rate limit (429)"
		if reason == domain.ReasonQuotaMonthly {
			head = "Cota mensal da assinatura esgotada (429)"
		}
	default:
		head = "HTTP " + strconv.Itoa(statusCode)
	}
	if disabledUntil != nil {
		head += " · reativação em " + disabledUntil.Format("02/01 15:04")
	}
	head += " · " + strconv.FormatInt(latency.Milliseconds(), 10) + "ms"
	if reason != "" {
		head += " [" + string(reason) + "]"
	}
	return head
}

// wipeBytes sobrescreve o slice com zeros (defesa em profundidade para o
// plaintext da chave). Best-effort; o GC eventualmente liberaria.
func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
