package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/quota"
)

// =============================================================================
// Botão "antecipar renovação" (gift reset) no trecho "cota no provedor".
//
// A Z.ai concede resets bancados de janela (5h/semanal) que o titular pode
// consumir para zerar a janela na hora, antecipando a renovação natural. Este
// handler é a ação do admin sobre eles (POST HTMX do partial de cota):
//
//	POST /api/web/admin/keys/{id}/quota/gift-reset   body: window=5h|weekly
//
// A escolha do registro fica no SERVIDOR (o gift mais próximo de expirar entre
// os disponíveis — consumir é irreversível e o gift expira); a UI nunca manda
// recordId. Após o consumo bem-sucedido a cota é relida (force) e, quando a
// chave estava auto_disabled por quota_exceeded e NÃO sobrou janela esgotada,
// a chave é reativada pela mesma guarda da reativação manual — é o desfecho
// que o botão existe para produzir: a chave volta a servir na hora, sem
// esperar a virada natural.
//
// Falhas são renderizadas DENTRO do fragmento (mesmo padrão do GET de cota):
// o envelope JSON vale para os endpoints JSON, e este devolve HTML pro HTMX.
// =============================================================================

// KeyGiftResetService é a porta consumer-side do reset bancado. Satisfeita
// pelo *quota.Service do wiring do main (mesma instância da leitura periódica
// e do painel de cota) — composição chave→decifra→provedor fica no serviço.
type KeyGiftResetService interface {
	GiftResets(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error)
	UseGiftReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, kind domain.QuotaWindowKind) (domain.QuotaGiftReset, error)
}

// SetGiftResetService injeta o serviço de gift reset usado pelo botão de
// antecipar renovação. Nil-safe: sem o serviço, o botão não aparece e o POST
// responde o fragmento com aviso (graceful degradation).
func (a *App) SetGiftResetService(svc KeyGiftResetService) {
	a.giftResetService = svc
}

// giftUrgentWindow é a janela de urgência do gift: expirando em menos de uma
// hora o gift está queimando — o botão muda para o tom de aviso.
const giftUrgentWindow = time.Hour

// giftFreshRemainingPct é a folga mínima para o consumo valer a pena: com 95%
// ou mais da janela restante (referência: openchamber), o botão fica
// desabilitado — o gift é não-renovável e gastar numa janela fresca é
// desperdício.
const giftFreshRemainingPct = 95.0

// giftSourceZai é a origem da fotografia que tem reset bancado (a Z.ai).
const giftSourceZai = "zai"

// attachGiftResets anota nos views das janelas o reset bancado disponível
// (mapa janela→gift do serviço). Melhor esforço: serviço ausente, provedor
// sem a capacidade ou falha na listagem deixam o fragmento como está — sem
// botão e sem erro (o carregamento comum do painel não pode pagar uma falha
// de gift). A consulta é gated pela origem da fotografia ("zai"): Kimi e
// demais provedores não têm reset bancado, e a consulta decifraria a chave
// à toa só para receber not_supported.
func (a *App) attachGiftResets(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, vm *keyQuotaView) {
	if a.giftResetService == nil || len(vm.Windows) == 0 {
		return
	}
	if vm.Source != giftSourceZai {
		return
	}
	gifts, err := a.giftResetService.GiftResets(ctx, orgID, keyID)
	if err != nil || len(gifts) == 0 {
		// Sem gift (ou sem capacidade): estado normal, nada a relatar.
		return
	}
	now := time.Now()
	for i := range vm.Windows {
		gift, ok := gifts[vm.Windows[i].Kind]
		if !ok {
			continue
		}
		v := &keyQuotaGiftView{
			ExpireText: "expira " + gift.ExpireAt.Local().Format("02/01 15:04"),
			Urgent:     gift.ExpireAt.Sub(now) < giftUrgentWindow,
		}
		// Janela fresca (folga >= 95%): botão visível mas desabilitado — o
		// gift é escasso. Sem percentual informado não há como aferir, e o
		// botão segue habilitado: a decisão de consumir é do admin.
		if vm.Windows[i].HasPct && (100-vm.Windows[i].UsedPct) >= giftFreshRemainingPct {
			v.Disabled = true
		}
		vm.Windows[i].Gift = v
	}
}

// giftResetRequest é o payload do POST (form HTMX ou JSON): só a janela. O
// gift concreto (recordId/grantType) é escolhido no servidor.
type giftResetRequest struct {
	Window string `json:"window"`
}

// handleAdminKeyQuotaGiftReset consome o gift reset bancado de uma janela e
// devolve o fragmento de cota atualizado (mesma troca HTMX do GET).
//
// Rota: POST /api/web/admin/keys/{id}/quota/gift-reset — grupo da API admin
// (sessão + CSRF + role admin). Resposta SEMPRE em HTML (fragmento), com o
// desfecho na linha de mensagem — inclusive falha (2xx com aviso dentro do
// fragmento, para o HTMX trocar e o admin ler o porquê).
func (a *App) handleAdminKeyQuotaGiftReset(w http.ResponseWriter, r *http.Request) {
	if !a.requireRenderer(w) {
		return
	}
	sess := sessionFromContext(r.Context())
	if sess == nil {
		// sessionAuthMiddleware já garante a sessão; defensivo.
		writeAPIError(w, http.StatusUnauthorized, "unauthenticated", "session required")
		return
	}
	orgID, keyID := domain.OrganizationID(sess.OrgID), pathKeyID(r.URL.Path)
	if keyID <= 0 {
		a.renderGiftResetOutcome(r, w, sess, keyID, "chave inválida", "error")
		return
	}
	var req giftResetRequest
	if err := parseJSON(r, &req, 4*1024); err != nil || req.Window == "" {
		a.renderGiftResetOutcome(r, w, sess, keyID, "janela não informada", "error")
		return
	}
	kind := domain.QuotaWindowKind(req.Window)
	if kind != domain.QuotaWindow5h && kind != domain.QuotaWindowWeekly {
		a.renderGiftResetOutcome(r, w, sess, keyID, "janela sem reset bancado", "error")
		return
	}
	if a.giftResetService == nil {
		a.renderGiftResetOutcome(r, w, sess, keyID, "consumo de gift reset não configurado", "muted")
		return
	}

	// Estado anterior da chave decide a reativação (só auto_disabled por cota;
	// manual_disabled é decisão do admin e o gift não a revê). Sem repo
	// (testes sem DB), o desfecho segue sem reativação.
	var prev *domain.ProviderKey
	if a.keyRepo != nil {
		k, err := a.keyRepo.GetByID(r.Context(), orgID, domain.ID(keyID))
		if err != nil {
			a.renderGiftResetOutcome(r, w, sess, keyID, giftFailureText(err), "error")
			return
		}
		prev = k
	}

	gift, err := a.giftResetService.UseGiftReset(r.Context(), orgID, domain.ID(keyID), kind)
	if err != nil {
		// Falha do consumo: o estado da chave não muda; o fragmento volta com
		// a mensagem do porquê e a fotografia que já existe.
		logGiftFailure(keyID, kind, err)
		a.renderGiftResetOutcome(r, w, sess, keyID, giftFailureText(err), "error")
		return
	}

	message, snap, reactivated := a.afterGiftReset(r.Context(), orgID, domain.ID(keyID), kind, prev)
	a.auditKeyTransition(r, sess, int64(keyID), "provider_key.gift_reset_use", map[string]any{
		"window":          string(kind),
		"record_id":       gift.RecordID,
		"gift_expires_at": gift.ExpireAt.UTC().Format(time.RFC3339),
		"reactivated":     reactivated,
	})

	vm := keyQuotaView{KeyID: int64(keyID), CSRFToken: sess.CSRFToken}
	if snap != nil {
		vm = newKeyQuotaView(int64(keyID), *snap)
		a.attachGiftResets(r.Context(), orgID, domain.ID(keyID), &vm)
		vm.CSRFToken = sess.CSRFToken
	}
	vm.GiftMessage = message
	vm.GiftMessageTone = "success"
	a.attachKeyReturnOOB(r, &vm)
	a.renderKeyQuota(w, vm)
}

// afterGiftReset roda o desfecho do consumo com sucesso: relê a cota (force) e
// reativa a chave quando ela estava auto_disabled por quota_exceeded e não
// sobrou janela esgotada. Devolve a mensagem para o painel, a fotografia fresca
// (nil quando a releitura falhou — o fragmento segue sem cota) e se reativou.
//
// A guarda é a mesma da reativação manual: só o no_plan positivo recusa —
// qualquer outro resultado da releitura (rede, formato, sem serviço) mantém a
// chave como está, com mensagem honesta sobre o que falta.
func (a *App) afterGiftReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, kind domain.QuotaWindowKind, prev *domain.ProviderKey) (string, *domain.QuotaSnapshot, bool) {
	label := giftWindowLabel(kind)
	snap, err := a.keyQuotaService.GetKeyQuota(ctx, orgID, keyID, true)
	if err != nil {
		if quotaReadSaysNoPlan(err) {
			return "gift aplicado: janela " + label + " renovada — mas a conta está sem plano de código; a chave segue desativada", nil, false
		}
		return "gift aplicado: janela " + label + " renovada; não foi possível reler a cota agora", nil, false
	}

	// Janela ainda esgotada (outra janela, ex.: 5h consumida além da semanal):
	// a chave continua bloqueada até a renovação que sobrou.
	if reset, blocked := snap.BlockedReset(time.Now()); blocked {
		return "gift aplicado: janela " + label + " renovada; a chave segue bloqueada por outra janela até " + reset.Local().Format("02/01 15:04"), &snap, false
	}

	// Sem janela esgotada: reativa quando o bloqueio era automático por cota.
	if prev != nil && prev.Status == domain.KeyStatusAutoDisabled && prev.DisabledReason != nil && *prev.DisabledReason == domain.ReasonQuotaExceeded {
		if a.keyRepo == nil {
			return "gift aplicado: janela " + label + " renovada", &snap, false
		}
		if err := a.keyRepo.Reactivate(ctx, orgID, keyID); err != nil {
			return "gift aplicado: janela " + label + " renovada, mas falhou ao reativar a chave: " + err.Error(), &snap, false
		}
		return "gift aplicado: janela " + label + " renovada — chave reativada e de volta ao pool", &snap, true
	}
	return "gift aplicado: janela " + label + " renovada", &snap, false
}

// renderGiftResetOutcome devolve o fragmento de cota com um desfecho de falha
// (mensagem na linha do gift). Melhor esforço: com fotografia em cache (leitura
// não-force), o fragmento mostra a cota normalmente junto do aviso.
func (a *App) renderGiftResetOutcome(r *http.Request, w http.ResponseWriter, sess *sessionContext, keyID int64, message, tone string) {
	vm := keyQuotaView{KeyID: int64(keyID), CSRFToken: sess.CSRFToken}
	if a.keyQuotaService != nil && keyID > 0 {
		snap, err := a.keyQuotaService.GetKeyQuota(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(keyID), false)
		if err == nil {
			vm = newKeyQuotaView(int64(keyID), snap)
			a.attachGiftResets(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(keyID), &vm)
			vm.CSRFToken = sess.CSRFToken
		}
	}
	vm.GiftMessage = message
	vm.GiftMessageTone = tone
	a.attachKeyReturnOOB(r, &vm)
	a.renderKeyQuota(w, vm)
}

// giftWindowLabel traduz a janela para a mensagem do painel.
func giftWindowLabel(kind domain.QuotaWindowKind) string {
	switch kind {
	case domain.QuotaWindow5h:
		return "5h"
	case domain.QuotaWindowWeekly:
		return "semanal"
	}
	return string(kind)
}

// giftFailureText traduz a falha do consumo em texto claro para o admin.
func giftFailureText(err error) string {
	switch {
	case errors.Is(err, postgres.ErrNotFound):
		return "chave não encontrada"
	case errors.Is(err, quota.ErrGiftUnsupported):
		return "este provedor não tem reset bancado"
	case errors.Is(err, quota.ErrNoGiftAvailable):
		return "sem gift reset disponível para esta janela"
	}
	if kind, ok := domain.QuotaErrorKindOf(err); ok {
		switch kind {
		case domain.QuotaErrNotSupported:
			return "este provedor não tem reset bancado"
		case domain.QuotaErrAuthFailed:
			return "autenticação recusada pelo provedor"
		case domain.QuotaErrNetwork:
			return "falha de rede ao contatar o provedor"
		case domain.QuotaErrNoPlan:
			return "a conta desta chave não tem plano de código ativo"
		}
		return "o provedor recusou o consumo do gift"
	}
	return "não foi possível consumir o gift reset"
}

// logGiftFailure loga a falha do consumo sem segredo (key_id, janela e classe
// do erro — nunca a chave nem a mensagem crua do provedor).
func logGiftFailure(keyID int64, kind domain.QuotaWindowKind, err error) {
	kindStr, ok := domain.QuotaErrorKindOf(err)
	if !ok {
		kindStr = "local"
	}
	slog.Warn("gift reset failed",
		"key_id", keyID, "window", string(kind), "kind", string(kindStr))
}
