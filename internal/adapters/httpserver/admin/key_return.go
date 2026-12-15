package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// keyReturnSource é a consulta mínima necessária para atualizar a área de
// status/retorno junto com o fragmento de cota. *postgres.KeyRepo a satisfaz.
type keyReturnSource interface {
	GetByID(ctx context.Context, orgID domain.OrganizationID, id domain.ID) (*domain.ProviderKey, error)
}

// keyReturnView é o view-model único da área de status/retorno do cartão,
// usado tanto na página completa quanto na substituição fora de banda (OOB).
type keyReturnView struct {
	ID            int64
	Status        string
	DisabledUntil *time.Time
	NoPlan        bool
	// MonthlyNoRenewal acende o aviso de cota mensal sem data de renovação
	// (#72) embaaixo da data provisória — ver keyMonthlyNoRenewal.
	MonthlyNoRenewal bool
	OutOfBand        bool
}

// keyMonthlyNoRenewal diz se o cartão deve avisar que não há como calcular o
// retorno da cota mensal da assinatura (#72): a chave está auto-desativada, a
// última recusa foi mensal (dica gravada = marcador do domínio) e a data de
// renovação do plano não está preenchida. A data persistida nessa chave é a
// provisória de sempre (Retry-After/1h ou espera progressiva) — a leitura não
// vê a mensal e, sem a âncora, não há data melhor. Serve ao DTO montado da
// entidade (keyListItemFromDomain) e ao montado direto do SQL (listKeyItems);
// planRenewalDate é o "YYYY-MM-DD" da listagem (nil = vazio).
func keyMonthlyNoRenewal(status string, lastErrorHint, planRenewalDate *string) bool {
	return status == string(domain.KeyStatusAutoDisabled) &&
		lastErrorHint != nil && *lastErrorHint == domain.HintMonthlyNoRenewal &&
		planRenewalDate == nil
}

// newKeyReturnView monta a área a partir do estado persistido e do desfecho
// mais recente. Só no_plan suprime a data; ausência de leitura, sucesso e as
// demais classes de erro preservam a apresentação anterior.
func newKeyReturnView(key keyListItem, outcomes domain.QuotaOutcomeView, outOfBand bool) keyReturnView {
	vm := keyReturnView{
		ID:               key.ID,
		Status:           key.Status,
		DisabledUntil:    key.DisabledUntil,
		MonthlyNoRenewal: key.MonthlyNoRenewal,
		OutOfBand:        outOfBand,
	}
	if outcomes != nil {
		outcome, ok := outcomes.LastOutcome(domain.ID(key.ID))
		vm.NoPlan = ok && outcome.Kind == domain.QuotaErrNoPlan
	}
	return vm
}

// setKeyReturnViews preenche os campos de apresentação das chaves da página.
// As flags NoPlan e MonthlyNoRenewal ficam também no item da listagem para
// tornar explícito o estado usado pelo template; Return contém o view-model
// consumido pelo partial.
func (a *App) setKeyReturnViews(keys []keyListItem) {
	for i := range keys {
		vm := newKeyReturnView(keys[i], a.quotaOutcomeView, false)
		keys[i].NoPlan = vm.NoPlan
		keys[i].Return = vm
	}
}

// attachKeyReturnOOB carrega o estado atual da chave e acrescenta ao fragmento
// de cota a mesma área renderizada na página. Falha ao carregar a chave não
// apaga nem impede a resposta principal de cota: apenas omite a troca OOB.
func (a *App) attachKeyReturnOOB(r *http.Request, vm *keyQuotaView) {
	if a.quotaOutcomeView == nil || vm.KeyID <= 0 {
		return
	}
	sess := sessionFromContext(r.Context())
	if sess == nil {
		return
	}

	source := a.keyReturnRepo
	if source == nil {
		if a.pool == nil || a.keyRepo == nil {
			return
		}
		source = a.keyRepo
	}
	key, err := source.GetByID(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(vm.KeyID))
	if err != nil || key == nil {
		return
	}
	item := keyListItemFromDomain(key)
	ret := newKeyReturnView(item, a.quotaOutcomeView, true)
	vm.Return = &ret
}
