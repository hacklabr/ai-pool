package admin

import (
	"strconv"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Ocupação das chaves no painel (RF-21, issue #67, ADR-0020).
//
// A lista de chaves (API JSON e página) expõe, por chave, as requisições em
// curso, se está ocupada (recusa de concorrência do provedor valendo) e
// quantas esperam vaga — lidos da domain.KeyOccupancyView (o MESMO KeySlots
// do routing), injetada por SetKeyOccupancyView. Nil-safe: sem a view os
// campos ficam em zero e, com omitempty, ausentes do JSON — nunca 500.
// =============================================================================

// applyKeyOccupancy preenche Inflight/Saturated/Waiters (e o texto do
// rodapé) de cada chave a partir da view injetada. Sem view, não toca em nada.
func (a *App) applyKeyOccupancy(keys []keyListItem) {
	if a.keyOccupancyView == nil {
		return
	}
	for i := range keys {
		keyID := domain.ID(keys[i].ID)
		keys[i].Inflight = a.keyOccupancyView.Inflight(keyID)
		keys[i].Saturated = a.keyOccupancyView.IsSaturated(keyID)
		keys[i].Waiters = a.keyOccupancyView.Waiters(keyID)
		keys[i].Occupancy = occupancyText(keys[i].Inflight, keys[i].Waiters)
	}
}

// occupancyText monta o rodapé "N em curso · M na fila" — cada trecho só
// quando há algo; vazio quando nada está em curso nem na fila.
func occupancyText(inflight, waiters int) string {
	text := ""
	if inflight > 0 {
		text = pluralize(inflight, "em curso")
	}
	if waiters > 0 {
		if text != "" {
			text += " · "
		}
		text += pluralize(waiters, "na fila")
	}
	return text
}

// pluralize monta "1 em curso" / "3 em curso".
func pluralize(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return itoaAdmin(n) + " " + what
}

// itoaAdmin converte int → string (strconv).
func itoaAdmin(n int) string {
	return strconv.Itoa(n)
}

// parseConcurrencyWaitCap valida os campos do teto de espera por vaga do
// payload de edição: o da API em milissegundos e o do formulário em minutos.
// Presente, o minutos vence (é o que o admin digitou). Ausente/vazio/0 → nil
// (NULL = teto global); negativo em qualquer unidade é erro legível.
func parseConcurrencyWaitCap(ms, minutes *int64) (*time.Duration, string) {
	if minutes != nil {
		if *minutes < 0 {
			return nil, "espera máxima por vaga deve ser maior ou igual a zero"
		}
		if *minutes == 0 {
			return nil, ""
		}
		d := time.Duration(*minutes) * time.Minute
		return &d, ""
	}
	if ms == nil {
		return nil, ""
	}
	if *ms < 0 {
		return nil, "concurrency_wait_cap_ms deve ser maior ou igual a zero"
	}
	if *ms == 0 {
		return nil, ""
	}
	d := time.Duration(*ms) * time.Millisecond
	return &d, ""
}
