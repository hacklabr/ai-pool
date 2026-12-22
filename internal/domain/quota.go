package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// =============================================================================
// Cota real do plano por chave (RF-14).
//
// Os planos usados pelo pool (Z.ai GLM Coding Plan, Kimi Code) expõem uma API
// de uso autenticada pela própria chave do plano. O pool lê essa API e guarda,
// por chave, uma FOTOGRAFIA (QuotaSnapshot) das janelas de cota (5h, semanal,
// mensal e as demais que o provedor informar): percentual usado, quando
// renova e nome do plano. A fotografia alimenta o painel, a data de
// desbloqueio, a escolha de chave e a desativação antecipada.
//
// Este arquivo é PURO (sem I/O): entidades, a porta do leitor (QuotaReader),
// a porta da última leitura em memória (QuotaView) e helpers de interpretação.
//
// Princípios:
//   - Falha é classificada (QuotaErrorKind) e NUNCA vira número: janela sem
//     percentual informado fica com UsedPct nil — nunca 0%.
//   - O segredo da chave vive só durante a chamada ao provedor (ver QuotaReader).
//   - A estimativa local do ciclo (plancycle.go) continua existindo como plano B
//     para provedores sem leitura.
// =============================================================================

// QuotaWindowKind identifica a janela de cota de forma estável entre provedores.
type QuotaWindowKind string

const (
	QuotaWindow5h      QuotaWindowKind = "5h"
	QuotaWindowWeekly  QuotaWindowKind = "weekly"
	QuotaWindowMonthly QuotaWindowKind = "monthly"
	QuotaWindowOther   QuotaWindowKind = "other"
)

// QuotaWindow é uma janela de cota do plano, já normalizada pelo leitor.
type QuotaWindow struct {
	Kind      QuotaWindowKind // estável entre provedores
	Label     string          // texto de exibição: "5h", "semanal", "mensal", "MCP Tools"
	Duration  time.Duration   // 0 quando o provedor não informa
	UsedPct   *float64        // 0..100; nil se o provedor não informa
	ResetAt   *time.Time      // renovação da janela; nil se ausente ou inválida
	Unit      string          // unidade de Used/Total/Remaining ("credits", "tokens"); "" sem valores
	Used      *float64
	Total     *float64
	Remaining *float64
}

// QuotaGiftReset é um reset bancado de janela de cota (Z.ai GLM Coding
// Plan): o provedor concede resets que o titular pode aplicar para zerar a
// janela na hora, antecipando a renovação natural. Consumir é irreversível e
// o gift expira se não for usado — por isso a UI mostra a expiração e só
// habilita o consumo quando a janela já está cara.
//
// O gift vive FORA da fotografia (QuotaSnapshot): ele vem de outro endpoint
// do provedor e é lido sob demanda pelo painel — a leitura de cota usada no
// roteamento não faz essa chamada extra.
type QuotaGiftReset struct {
	RecordID  int64     // identificador do gift na API do provedor
	ExpireAt  time.Time // após isso o gift não é mais utilizável
	GrantType string    // escopo da concessão ("GLOBAL" na prática); "" quando o provedor não informa
}

// QuotaSnapshot é a fotografia da cota de uma chave num instante.
type QuotaSnapshot struct {
	KeyID, ProviderID ID
	Source            string // "zai" | "kimi"
	PlanLabel         string
	Windows           []QuotaWindow
	ReadAt            time.Time
}

// IsFresh reporta se a fotografia pode ser reaproveitada: foi lida há no
// máximo maxAge. Fotografia sem ReadAt nunca é fresca.
func (s QuotaSnapshot) IsFresh(now time.Time, maxAge time.Duration) bool {
	if s.ReadAt.IsZero() {
		return false
	}
	return now.Sub(s.ReadAt) <= maxAge
}

// MaxUsedPct devolve o maior UsedPct entre as janelas (cópia; mutável pelo
// caller sem afetar a fotografia). nil quando nenhuma janela informa percentual.
func (s QuotaSnapshot) MaxUsedPct() *float64 {
	var max *float64
	for i := range s.Windows {
		p := s.Windows[i].UsedPct
		if p == nil {
			continue
		}
		if max == nil || *p > *max {
			v := *p
			max = &v
		}
	}
	return max
}

// HeadroomPct devolve 100 − MaxUsedPct (a folga da janela mais cheia). nil
// quando não há percentual informado.
func (s QuotaSnapshot) HeadroomPct() *float64 {
	max := s.MaxUsedPct()
	if max == nil {
		return nil
	}
	h := 100 - *max
	return &h
}

// OverThresholdWindows devolve as janelas com UsedPct >= pct, na ordem em que
// o provedor as informou. Janelas sem percentual nunca entram.
func (s QuotaSnapshot) OverThresholdWindows(pct float64) []QuotaWindow {
	var out []QuotaWindow
	for _, w := range s.Windows {
		if w.UsedPct != nil && *w.UsedPct >= pct {
			out = append(out, w)
		}
	}
	return out
}

// BlockedReset devolve, entre as janelas com UsedPct >= 100 E ResetAt futuro, a
// renovação mais tardia — a data em que a chave volta a ter cota em TODAS as
// janelas esgotadas. ok=false se não houver nenhuma janela nesse estado.
func (s QuotaSnapshot) BlockedReset(now time.Time) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, w := range s.Windows {
		if w.UsedPct == nil || *w.UsedPct < 100 || w.ResetAt == nil || !w.ResetAt.After(now) {
			continue
		}
		if !found || w.ResetAt.After(latest) {
			latest = *w.ResetAt
			found = true
		}
	}
	return latest, found
}

// QuotaErrorKind classifica uma falha na leitura de cota. Os valores coincidem
// com o rótulo `result` da métrica aipp_quota_reads_total.
type QuotaErrorKind string

const (
	QuotaErrNotSupported QuotaErrorKind = "not_supported"
	QuotaErrAuthFailed   QuotaErrorKind = "auth_failed"
	QuotaErrProvider     QuotaErrorKind = "provider_error"
	QuotaErrMalformed    QuotaErrorKind = "malformed_response"
	QuotaErrNetwork      QuotaErrorKind = "network_error"
	// QuotaErrNoPlan é o caso POSITIVO "a conta desta chave não tem plano de
	// código ativo no provedor": a chave autentica, o provedor respondeu, mas
	// não há plano de onde ler cota. É a única classe de erro que autoriza a
	// tirar a chave do pool e a recusar a sua ativação — rede, provedor e
	// formato não dizem nada sobre o plano.
	QuotaErrNoPlan QuotaErrorKind = "no_plan"
)

// QuotaError é o erro classificado de uma leitura de cota.
type QuotaError struct {
	Kind   QuotaErrorKind
	Source string // "zai" | "kimi"; vazio quando o provedor não chegou a responder
	Status int    // status HTTP, quando houver
	Msg    string // já sanitizado e curto; nunca contém a chave
}

// Error formata o erro para logs. Nunca inclui a chave — só tipo, origem,
// status e a mensagem já sanitizada.
func (e *QuotaError) Error() string {
	out := "quota read: " + string(e.Kind)
	if e.Source != "" {
		out += " (" + e.Source + ")"
	}
	if e.Status > 0 {
		out += fmt.Sprintf(" HTTP %d", e.Status)
	}
	if e.Msg != "" {
		out += ": " + e.Msg
	}
	return out
}

// QuotaErrorKindOf devolve a classificação de err quando ele é (ou envolve) um
// *QuotaError. ok=false para qualquer outro erro.
func QuotaErrorKindOf(err error) (QuotaErrorKind, bool) {
	var qe *QuotaError
	if errors.As(err, &qe) {
		return qe.Kind, true
	}
	return "", false
}

// QuotaReader lê a cota na API de uso. O segredo vem descriptografado e existe
// só durante a chamada.
type QuotaReader interface {
	Supports(providerBaseURL string) bool
	// KeyID, ProviderID e ReadAt são preenchidos por quem chama.
	ReadQuota(ctx context.Context, providerBaseURL, apiKey string) (*QuotaSnapshot, error)
}

// QuotaView guarda a última leitura por chave, em memória. Get é O(1), sem
// I/O — pode ser consultada no caminho de escolha de chave.
type QuotaView interface {
	Get(keyID ID) (QuotaSnapshot, bool)
	Put(snap QuotaSnapshot)
}

// QuotaOutcome é o resultado da última tentativa de leitura de uma chave.
// Kind vazio significa que a leitura no provedor terminou com sucesso.
type QuotaOutcome struct {
	Kind QuotaErrorKind
	At   time.Time
}

// QuotaOutcomeView é uma extensão opcional de QuotaView: guarda também o
// desfecho da última tentativa, inclusive quando ela não produz fotografia.
type QuotaOutcomeView interface {
	PutOutcome(keyID ID, outcome QuotaOutcome)
	LastOutcome(keyID ID) (QuotaOutcome, bool)
}
