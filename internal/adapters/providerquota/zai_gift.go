package providerquota

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Gift reset da Z.ai — resets bancados de janela de cota (GLM Coding Plan).
//
// O provedor concede resets que o titular aplica para zerar a janela (5h ou
// semanal) na hora, antecipando a renovação natural. Dois endpoints, ambos
// autenticados pela própria chave do plano e NÃO documentados (formato de
// referência: openchamber, providers/zai.ts):
//
//	GET  https://api.z.ai/api/biz/customer-package-reset/list?targetType=PERSONAL
//	  → {code, success, msg, data: {fiveHourResets: [...], weekResets: [...]}}
//	    registro: {available, recordId, expireTime, grantType}; expireTime é
//	    "YYYY-MM-DD HH:MM:SS" no fuso +08:00.
//	POST https://api.z.ai/api/biz/customer-package-reset/use
//	  body: {targetType: "PERSONAL", resetType: "FIVE_HOUR"|"WEEK", recordId,
//	         requestId: <uuid>, grantType: "GLOBAL"}
//
// Consumir é irreversível e o gift expira: a escolha do registro fica no
// servidor (o mais próximo de expirar entre os disponíveis), nunca na UI.
//
// A capacidade é OPCIONAL na tabela de hosts: só a Z.ai tem linha. Os demais
// provedores devolvem not_supported — nunca uma chamada inventada.
// Segurança: mesmo disciplina do ReadQuota — a chave só no header
// Authorization, logger recebe host/status/duração, corpo limitado, mensagem
// de erro sem a chave. Este arquivo nunca usa slog.Default().
// =============================================================================

const (
	// zaiGiftListURL e zaiGiftUseURL são URLs FIXAS da API da Z.ai
	// (constantes de wiring; nunca montadas a partir de entrada).
	zaiGiftListURL = "https://api.z.ai/api/biz/customer-package-reset/list?targetType=PERSONAL"
	zaiGiftUseURL  = "https://api.z.ai/api/biz/customer-package-reset/use"

	// Valores fixos do corpo do consumo (formato da Z.ai).
	zaiGiftTargetType = "PERSONAL"
	zaiGrantGlobal    = "GLOBAL"

	// resetType da janela na API da Z.ai: 5h e semanal. As demais janelas
	// (mensal MCP) não têm gift.
	zaiGiftTypeFiveHour = "FIVE_HOUR"
	zaiGiftTypeWeek     = "WEEK"

	// Campos das listas de gifts na resposta (formato da Z.ai).
	zaiGiftFieldFiveHour = "fiveHourResets"
	zaiGiftFieldWeek     = "weekResets"
)

// reZaiGiftExpire reconhece o expireTime do gift: "YYYY-MM-DD HH:MM:SS".
var reZaiGiftExpire = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$`)

// zaiGiftZone é o fuso declarado da Z.ai para expireTime (openchamber parseia
// com o offset fixo +08:00 — o horário vem de Pequim, não do leitor).
var zaiGiftZone = time.FixedZone("UTC+8", 8*3600)

// giftEntry é uma linha da tabela de gifts: URLs fixas de listagem e consumo.
type giftEntry struct {
	listURL string
	useURL  string
}

// defaultGifts devolve uma cópia da tabela default de gifts (api.z.ai).
func defaultGifts() map[string]giftEntry {
	return map[string]giftEntry{
		normalizeHost(zaiHost): {listURL: zaiGiftListURL, useURL: zaiGiftUseURL},
	}
}

// WithGiftResetHost registra — ou substitui a linha default de — um host na
// tabela de gifts: listURL e useURL são URLs FIXAS dos endpoints de reset
// bancado (nunca montadas a partir de entrada). Usado pelos testes para
// apontar a Z.ai a um httptest.Server. Linha vazia não é registrada.
func WithGiftResetHost(host, listURL, useURL string) Option {
	return func(r *Registry) {
		key := normalizeHost(host)
		if key == "" || listURL == "" || useURL == "" {
			return
		}
		r.gifts[key] = giftEntry{listURL: listURL, useURL: useURL}
	}
}

// zaiGiftFromRecord converte um registro da lista em gift do domínio.
// ok=false para registro sem as peças obrigatórias (available true, recordId
// numérico, expireTime no formato da Z.ai e ainda no futuro).
func zaiGiftFromRecord(record map[string]any, now time.Time) (domain.QuotaGiftReset, bool) {
	if avail, ok := record["available"].(bool); !ok || !avail {
		return domain.QuotaGiftReset{}, false
	}
	id, ok := asNumber(record["recordId"])
	if !ok || id < 1 {
		return domain.QuotaGiftReset{}, false
	}
	expireAt, ok := parseZaiGiftExpire(record["expireTime"], now)
	if !ok {
		return domain.QuotaGiftReset{}, false
	}
	gift := domain.QuotaGiftReset{
		RecordID: int64(id),
		ExpireAt: expireAt,
	}
	if gt, ok := asString(record["grantType"]); ok && gt != "" {
		gift.GrantType = gt
	}
	return gift, true
}

// parseZaiGiftExpire interpreta o expireTime do gift: "YYYY-MM-DD HH:MM:SS"
// no fuso +08:00 (formato da Z.ai). ok=false para formato estranho, data
// inválida ou gift já expirado.
func parseZaiGiftExpire(v any, now time.Time) (time.Time, bool) {
	s, ok := asString(v)
	if !ok || !reZaiGiftExpire.MatchString(s) {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, zaiGiftZone)
	if err != nil || !t.After(now) {
		return time.Time{}, false
	}
	return t, true
}

// pickZaiGift escolhe, entre os registros da lista, o gift utilizável com a
// expiração MAIS PRÓXIMA — a referência usa o mesmo critério: se vai consumir
// um recurso que expira, gasta primeiro o que expira primeiro. Registros sem
// as peças obrigatórias são pulados (não são erro: a lista pode vir mista).
func pickZaiGift(records []any, now time.Time) (domain.QuotaGiftReset, bool) {
	var best domain.QuotaGiftReset
	found := false
	for _, item := range records {
		record, ok := asObject(item)
		if !ok {
			continue
		}
		gift, ok := zaiGiftFromRecord(record, now)
		if !ok {
			continue
		}
		if !found || gift.ExpireAt.Before(best.ExpireAt) {
			best, found = gift, true
		}
	}
	return best, found
}

// parseZaiGiftList interpreta a resposta do endpoint de listagem:
//
//   - status ≠ 200 → statusError (401/403 = auth_failed; resto provider_error);
//   - falha no envelope → classificada por zaiEnvelopeError (as classes são as
//     mesmas da leitura de cota: a chave e a conta são as mesmas);
//   - data.fiveHourResets / data.weekResets → o melhor gift de cada janela;
//     lista ausente ou vazia NÃO é erro: plano sem gift devolve mapa vazio.
//
// now decide a expiração (clock injetável para testes).
func parseZaiGiftList(status int, body []byte, now time.Time) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error) {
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
	gifts := make(map[domain.QuotaWindowKind]domain.QuotaGiftReset, 2)
	if five, ok := asArray(data[zaiGiftFieldFiveHour]); ok {
		if gift, ok := pickZaiGift(five, now); ok {
			gifts[domain.QuotaWindow5h] = gift
		}
	}
	if week, ok := asArray(data[zaiGiftFieldWeek]); ok {
		if gift, ok := pickZaiGift(week, now); ok {
			gifts[domain.QuotaWindowWeekly] = gift
		}
	}
	return gifts, nil
}

// zaiGiftResetType mapeia a janela estável para o resetType da API da Z.ai.
func zaiGiftResetType(kind domain.QuotaWindowKind) (string, bool) {
	switch kind {
	case domain.QuotaWindow5h:
		return zaiGiftTypeFiveHour, true
	case domain.QuotaWindowWeekly:
		return zaiGiftTypeWeek, true
	}
	return "", false
}

// newGiftRequestID gera o requestId do consumo: 16 bytes aleatórios em hex
// (crypto/rand). A Z.ai usa o campo para idempotência — cada consumo tem de
// ter o seu. Falha de rand é de sistema: volta como erro de rede.
func newGiftRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("gift request id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// giftCall executa uma chamada aos endpoints de gift com a mesma disciplina do
// ReadQuota: Bearer no header, Accept JSON, timeout por contexto, corpo
// limitado e corpo de erro redigido (a chave nunca sai numa mensagem).
func (r *Registry) giftCall(ctx context.Context, method, url, apiKey string, body []byte) (int, []byte, *domain.QuotaError) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		// URL da tabela é constante de wiring: só falha por erro de programação.
		return 0, nil, &domain.QuotaError{Kind: domain.QuotaErrMalformed, Msg: "URL de gift inválida"}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		r.logger.Debug("gift request failed",
			"host", hostKey(url), "duration_ms", time.Since(start).Milliseconds())
		return 0, nil, &domain.QuotaError{Kind: domain.QuotaErrNetwork, Msg: "falha ao contatar a API de gift do provedor"}
	}
	defer func() { _ = resp.Body.Close() }()
	r.logger.Debug("gift response",
		"host", hostKey(url), "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())

	status := resp.StatusCode
	limit := r.maxBody
	if status != http.StatusOK {
		limit = errorBodyMax
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, nil, &domain.QuotaError{Kind: domain.QuotaErrNetwork, Status: status, Msg: "falha ao ler a resposta da API de gift"}
	}
	if int64(len(respBody)) > limit {
		if status == http.StatusOK {
			return 0, nil, &domain.QuotaError{Kind: domain.QuotaErrMalformed, Status: status, Msg: "resposta da API de gift acima do limite de tamanho"}
		}
		respBody = respBody[:limit]
	}
	if status != http.StatusOK {
		respBody = []byte(redactKey(string(respBody), apiKey))
	}
	return status, respBody, nil
}

// ListGiftResets lista, por janela (5h e semanal), o gift reset disponível da
// chave na API da Z.ai. Janela sem gift fica fora do mapa (ausência NÃO é
// erro: plano sem concessão devolve mapa vazio). Erros são *domain.QuotaError
// classificados; host sem linha na tabela de gifts → not_supported.
func (r *Registry) ListGiftResets(ctx context.Context, providerBaseURL, apiKey string) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error) {
	host := hostKey(providerBaseURL)
	entry, ok := r.gifts[host]
	if host == "" || !ok {
		return nil, &domain.QuotaError{
			Kind: domain.QuotaErrNotSupported,
			Msg:  "sem gift reset para o host do provedor",
		}
	}
	status, body, qerr := r.giftCall(ctx, http.MethodGet, entry.listURL, apiKey, nil)
	if qerr != nil {
		return nil, qerr
	}
	gifts, perr := parseZaiGiftList(status, body, time.Now())
	if perr != nil {
		return nil, perr
	}
	return gifts, nil
}

// UseGiftReset consome o gift identificado (recordID + grantType já escolhidos
// por quem lista — a UI nunca escolhe). kind só aceita 5h e semanal, os únicos
// com resetType na API da Z.ai. Sucesso = envelope do provedor sem falha.
func (r *Registry) UseGiftReset(ctx context.Context, providerBaseURL, apiKey string, kind domain.QuotaWindowKind, recordID int64, grantType string) error {
	host := hostKey(providerBaseURL)
	entry, ok := r.gifts[host]
	if host == "" || !ok {
		return &domain.QuotaError{
			Kind: domain.QuotaErrNotSupported,
			Msg:  "sem gift reset para o host do provedor",
		}
	}
	resetType, ok := zaiGiftResetType(kind)
	if !ok {
		return &domain.QuotaError{Kind: domain.QuotaErrMalformed, Msg: "janela sem gift reset"}
	}
	if grantType == "" {
		grantType = zaiGrantGlobal
	}
	requestID, err := newGiftRequestID()
	if err != nil {
		return &domain.QuotaError{Kind: domain.QuotaErrNetwork, Msg: "falha ao gerar o identificador do consumo"}
	}
	body, err := json.Marshal(map[string]any{
		"targetType": zaiGiftTargetType,
		"resetType":  resetType,
		"recordId":   recordID,
		"requestId":  requestID,
		"grantType":  grantType,
	})
	if err != nil {
		return &domain.QuotaError{Kind: domain.QuotaErrMalformed, Msg: "corpo do consumo inválido"}
	}
	status, respBody, qerr := r.giftCall(ctx, http.MethodPost, entry.useURL, apiKey, body)
	if qerr != nil {
		return qerr
	}
	root, ok := decodeObject(respBody)
	if !ok {
		return malformed(sourceZai, status)
	}
	if qerr := zaiEnvelopeError(root, status); qerr != nil {
		return qerr
	}
	// Envelope sem falha declarada: sucesso do consumo.
	return nil
}
