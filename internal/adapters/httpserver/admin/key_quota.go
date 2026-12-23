package admin

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Cota real no painel de chaves (RF-14).
//
// Cada linha da página de chaves tem um loader sob demanda (HTMX load + swap
// none). Uma leitura devolve OOB para as colunas 5h/semanal/mensal, ações de
// cota e retorno; demais janelas não são expostas nesse view-model. A lógica de leitura vive em
// internal/quota; aqui ficam apenas a porta consumer-side, o handler HTTP e o
// view-model do partial.
//
// Falhas são exibidas como texto claro, um por classe — nunca como 0%.
// =============================================================================

// KeyQuotaService é a porta consumer-side da leitura de cota real. Satisfeita
// pelo *quota.Service do wiring do main (mesma instância da leitura periódica).
type KeyQuotaService interface {
	GetKeyQuota(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, force bool) (domain.QuotaSnapshot, error)
}

// keyQuotaView é o view-model do partial partials/key_quota.html. Textos de
// exibição vêm pré-formatados; datas ficam cruas para os helpers do template.
type keyQuotaView struct {
	KeyID      int64
	ErrorText  string // não vazio: só o erro é exibido
	ErrorTone  string // tom do erro: "" (neutro) | "warning" | "muted"
	PlanLabel  string
	Source     string // origem da fotografia ("zai" | "kimi"); porta a consulta de gifts
	ReadAtText string // "HH:MM" no fuso local; exibido somente no menu
	Cells      []keyQuotaCellView
	OutOfBand  bool
	Return     *keyReturnView // área OOB da linha; nil mantém resposta antiga
	// CSRFToken da sessão: alimenta o hx-headers do botão de gift reset
	// (mutação HTMX). Vazio em respostas sem sessão (defensivo).
	CSRFToken string
	// GiftMessage é o desfecho de um consumo de gift (POST do botão):
	// sucesso ou falha, exibido dentro do fragmento. Vazio nas respostas do
	// GET — o carregamento comum não relata nada sobre gift.
	GiftMessage     string
	GiftMessageTone string // "success" | "error"
}

// keyQuotaCellView é uma das três colunas fixas. Window é nil quando o
// provedor não informou aquela janela; ErrorText mantém ausência e falhas
// acessíveis sem transformar o percentual em zero.
type keyQuotaCellView struct {
	KeyID     int64
	Kind      domain.QuotaWindowKind
	Label     string
	Window    *keyQuotaWindowView
	ErrorText string
	ErrorTone string
	Loading   bool
	OutOfBand bool
}

// keyQuotaGiftView é o reset bancado disponível para uma janela, já com os
// estados calculados no servidor (a UI não decide nada).
type keyQuotaGiftView struct {
	ExpireText string // "expira 23/01 14:32"
	Urgent     bool   // expira em menos de uma hora (o gift está queimando)
	Disabled   bool   // janela ainda fresca: consumir seria desperdício
}

// keyQuotaWindowView é uma janela de cota já formatada para exibição.
type keyQuotaWindowView struct {
	Label      string
	Kind       domain.QuotaWindowKind // estável entre provedores; alimenta o hx-vals do gift
	UsedText   string                 // "42" / "12.5" (percentual, sem o sinal) — vazio se o provedor não informa
	HasPct     bool                   // o provedor informa percentual: UsedPct/Band/BarPct são válidos
	UsedPct    float64
	Band       string // quotaBandNormal / attention / high / critical — "" sem percentual
	BarPct     string // percentual acessível, limitado a 100
	Exhausted  bool   // UsedPct >= 100
	DetailText string // "1.200 / 5.000 credits" — vazio sem valores absolutos
	ResetAt    *time.Time
	Gift       *keyQuotaGiftView // reset bancado disponível; nil = sem botão
}

// Faixas visuais calculadas sobre o percentual já arredondado: normal <70,
// atenção <85, alta <95 e crítica >=95. A partir de 100 a célula mostra a
// renovação abaixo do percentual.
const (
	quotaBandNormal    = "normal"
	quotaBandAttention = "attention"
	quotaBandHigh      = "high"
	quotaBandCritical  = "critical"

	quotaBandAttentionPct = 70.0
	quotaBandHighPct      = 85.0
	quotaBandCriticalPct  = 95.0
)

// Tons do texto de erro no bloco de cota.
const (
	quotaErrorToneWarning = "warning" // pede ação do admin
	quotaErrorToneMuted   = "muted"   // nada a fazer: só informa
)

// handleAdminKeyQuota devolve o trecho de tela com a cota real de uma chave.
//
// Rota: GET /web/admin/keys/{id}/quota — grupo de páginas (sessão + papel
// admin; GET não exige CSRF). `?refresh=1` ignora a última leitura em memória
// e força uma leitura nova no provedor.
//
// Devolve um fragmento HTML sem conteúdo principal, só alvos OOB da linha.
// Por isso os erros são renderizados DENTRO do fragmento, com texto em PT-BR —
// o envelope JSON de erro vale só para os endpoints JSON.
func (a *App) handleAdminKeyQuota(w http.ResponseWriter, r *http.Request) {
	if !a.requireRenderer(w) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		a.renderKeyQuota(w, keyQuotaView{ErrorText: "chave inválida"})
		return
	}
	if a.keyQuotaService == nil {
		a.renderKeyQuota(w, keyQuotaView{KeyID: id, ErrorText: "leitura de cota não configurada"})
		return
	}
	sess := sessionFromContext(r.Context())
	if sess == nil {
		// sessionAuthMiddleware já garante a sessão; defensivo.
		http.Redirect(w, r, "/web/login", http.StatusSeeOther)
		return
	}

	force := r.URL.Query().Get("refresh") == "1"
	snap, err := a.keyQuotaService.GetKeyQuota(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(id), force)
	var vm keyQuotaView
	if err != nil {
		vm = newKeyQuotaErrorView(id, err)
	} else {
		vm = newKeyQuotaView(id, snap)
		// Reset bancado disponível (Z.ai): melhor esforço — falha na listagem
		// só esconde o botão, nunca derruba o fragmento de cota.
		a.attachGiftResets(r.Context(), domain.OrganizationID(sess.OrgID), domain.ID(id), &vm)
	}
	vm.CSRFToken = sess.CSRFToken
	// O serviço já registrou o desfecho desta leitura; a área OOB usa esse
	// estado e o DisabledUntil atual para manter a célula de retorno coerente.
	a.attachKeyReturnOOB(r, &vm)
	a.renderKeyQuota(w, vm)
}

// renderKeyQuota escreve o partial como fragmento HTML.
func (a *App) renderKeyQuota(w http.ResponseWriter, vm keyQuotaView) {
	prepareKeyQuotaOOB(&vm)
	if err := a.renderer.renderPartial(w, "partials/key_quota.html", vm); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

// keyQuotaErrorText traduz o erro da leitura em texto claro para o admin.
// Um texto por classe; erros de infra local ficam genéricos. Só o erro do
// provedor mostra a mensagem dele (ver providerErrorText).
func keyQuotaErrorText(err error) string {
	if errors.Is(err, postgres.ErrNotFound) {
		return "chave não encontrada"
	}
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok {
		return "não foi possível ler a cota"
	}
	switch kind {
	case domain.QuotaErrNotSupported:
		return "sem leitura de cota para este provedor"
	case domain.QuotaErrAuthFailed:
		return "autenticação recusada pelo provedor"
	case domain.QuotaErrProvider:
		return providerErrorText(err)
	case domain.QuotaErrNoPlan:
		// (#60 B) Caso próprio: a conta não tem plano de código ativo — o
		// admin precisa ler isso, não "erro do provedor".
		return "sem plano de código ativo no provedor"
	case domain.QuotaErrMalformed:
		return "resposta do provedor não reconhecida"
	case domain.QuotaErrNetwork:
		return "falha de rede"
	default:
		return "não foi possível ler a cota"
	}
}

// providerErrorMsgMax é o tamanho máximo, em runas, da mensagem do provedor
// exibida no cartão.
const providerErrorMsgMax = 80

// newKeyQuotaErrorView monta o view-model de erro: texto claro + tom visual.
func newKeyQuotaErrorView(keyID int64, err error) keyQuotaView {
	return keyQuotaView{
		KeyID:     keyID,
		ErrorText: keyQuotaErrorText(err),
		ErrorTone: keyQuotaErrorTone(err),
	}
}

// keyQuotaErrorTone escolhe o tom do texto de erro no bloco de cota:
// "warning" para o que pede ação do admin (chave recusada, provedor
// reclamando), "muted" quando não há nada a fazer (provedor sem leitura de
// cota) e "" (neutro) para o resto — rede, resposta estranha, infra local.
func keyQuotaErrorTone(err error) string {
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok {
		return ""
	}
	switch kind {
	case domain.QuotaErrAuthFailed, domain.QuotaErrProvider:
		return quotaErrorToneWarning
	case domain.QuotaErrNotSupported:
		return quotaErrorToneMuted
	default:
		return ""
	}
}

// providerErrorText mostra o motivo que o próprio provedor informou no erro
// (plano expirado, sem pacote, payload vazio…) — o admin precisa ler "sem
// plano de código" em vez de "indisponível". A mensagem já vem sanitizada,
// curta e sem a chave (leitor + Registry); aqui só é truncada em runas
// (provedores respondem em chinês). Sem mensagem, o texto genérico.
func providerErrorText(err error) string {
	var qe *domain.QuotaError
	if !errors.As(err, &qe) || qe.Msg == "" {
		return "provedor indisponível"
	}
	msg := []rune(qe.Msg)
	if len(msg) > providerErrorMsgMax {
		return "erro do provedor: " + string(msg[:providerErrorMsgMax]) + "…"
	}
	return "erro do provedor: " + qe.Msg
}

// newKeyQuotaPageView monta os placeholders da página: três células fixas e o
// bloco de ações, ambos substituídos por OOB após uma única leitura por chave.
func newKeyQuotaPageView(keyID int64, csrfToken string) keyQuotaView {
	return keyQuotaView{
		KeyID:     keyID,
		CSRFToken: csrfToken,
		Cells: []keyQuotaCellView{
			{KeyID: keyID, Kind: domain.QuotaWindow5h, Label: "5h", Loading: true},
			{KeyID: keyID, Kind: domain.QuotaWindowWeekly, Label: "Semanal", Loading: true},
			{KeyID: keyID, Kind: domain.QuotaWindowMonthly, Label: "Mensal", Loading: true},
		},
	}
}

// newKeyQuotaView monta somente as janelas representadas pelas colunas fixas.
// MCP Tools e demais janelas não chegam ao view-model nem ao HTML.
func newKeyQuotaView(keyID int64, snap domain.QuotaSnapshot) keyQuotaView {
	vm := newKeyQuotaPageView(keyID, "")
	vm.PlanLabel = snap.PlanLabel
	vm.Source = snap.Source
	for i := range vm.Cells {
		vm.Cells[i].Loading = false
	}
	if !snap.ReadAt.IsZero() {
		vm.ReadAtText = snap.ReadAt.Local().Format("15:04")
	}
	cells := map[domain.QuotaWindowKind]int{
		domain.QuotaWindow5h:      0,
		domain.QuotaWindowWeekly:  1,
		domain.QuotaWindowMonthly: 2,
	}
	found := 0
	for _, w := range snap.Windows {
		index, ok := cells[w.Kind]
		if !ok {
			continue
		}
		window := newKeyQuotaWindowView(w)
		vm.Cells[index].Window = &window
		found++
	}
	if found == 0 {
		vm.ErrorText = "o provedor não informou janelas de cota"
	}
	return vm
}

// prepareKeyQuotaOOB garante células fixas inclusive em falhas de gift sem
// fotografia e marca todos os fragmentos devolvidos como atualizações OOB.
func prepareKeyQuotaOOB(vm *keyQuotaView) {
	if len(vm.Cells) != 3 {
		vm.Cells = newKeyQuotaPageView(vm.KeyID, vm.CSRFToken).Cells
	}
	vm.OutOfBand = true
	for i := range vm.Cells {
		vm.Cells[i].OutOfBand = true
		vm.Cells[i].Loading = false
		vm.Cells[i].ErrorText = vm.ErrorText
		vm.Cells[i].ErrorTone = vm.ErrorTone
	}
}

// newKeyQuotaWindowView formata uma janela. O percentual é arredondado a uma
// casa decimal e ÉSSE número alimenta texto, faixa e aria-valuenow — a tela
// nunca se contradiz nos limites. O valor acessível é limitado a 100%.
func newKeyQuotaWindowView(w domain.QuotaWindow) keyQuotaWindowView {
	v := keyQuotaWindowView{
		Label:      w.Label,
		Kind:       w.Kind,
		DetailText: formatQuotaDetail(w),
		ResetAt:    w.ResetAt,
	}
	if w.UsedPct == nil {
		return v
	}
	pct := math.Round(*w.UsedPct*10) / 10
	v.HasPct, v.UsedPct = true, pct
	v.UsedText = formatQuotaPct(pct)
	v.Band = quotaBand(pct)
	v.Exhausted = pct >= 100
	v.BarPct = formatQuotaPct(math.Min(math.Max(pct, 0), 100))
	return v
}

// quotaBand classifica o percentual usado (já arredondado) numa faixa visual.
func quotaBand(pct float64) string {
	switch {
	case pct >= quotaBandCriticalPct:
		return quotaBandCritical
	case pct >= quotaBandHighPct:
		return quotaBandHigh
	case pct >= quotaBandAttentionPct:
		return quotaBandAttention
	default:
		return quotaBandNormal
	}
}

// formatQuotaPct formata o percentual sem o sinal ("42", "12.5").
func formatQuotaPct(p float64) string {
	return strconv.FormatFloat(p, 'f', -1, 64)
}

// formatQuotaDetail formata "usado / total unidade" quando ambos existem.
func formatQuotaDetail(w domain.QuotaWindow) string {
	if w.Used == nil || w.Total == nil {
		return ""
	}
	s := formatQuotaAmount(*w.Used) + " / " + formatQuotaAmount(*w.Total)
	if w.Unit != "" {
		s += " " + w.Unit
	}
	return s
}

// formatQuotaAmount formata um valor absoluto: inteiros com separador de
// milhar (pt-BR), frações com uma casa decimal.
func formatQuotaAmount(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return groupThousands(int64(v))
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}
