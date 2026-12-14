package admin

import (
	"context"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Desbloqueio pela leitura no teste de chaves (RF-15).
//
// Quando o teste de chaves recebe 429 do provedor, a data de desbloqueio que
// ele grava é provisória (Retry-After ou fallback de 1h). O mesmo corretor do
// auto-disable do routing engine pode trocá-la pela renovação real da janela
// esgotada, lida em segundo plano — o teste nunca espera pela leitura.
//
// Aqui fica apenas a porta consumer-side e o setter; a lógica vive em
// internal/routing (QuotaUnlockCorrector).
// =============================================================================

// QuotaUnlockScheduler é a porta consumer-side da correção da data de
// desbloqueio pela leitura da cota real. Satisfeita pelo
// *routing.QuotaUnlockCorrector do wiring do main — a mesma instância do
// auto-disable do routing engine.
type QuotaUnlockScheduler interface {
	// Schedule dispara a resolução em segundo plano e retorna imediatamente.
	Schedule(parent context.Context, orgID domain.OrganizationID, keyID domain.ID, previousUntil time.Time, previousReason domain.KeyDisabledReason, layer string)
}

// SetQuotaUnlockCorrector injeta o corretor usado no teste de chaves (429).
// Nil-safe: sem corretor, nada é agendado e a data provisória fica valendo.
func (a *App) SetQuotaUnlockCorrector(c QuotaUnlockScheduler) {
	a.quotaUnlock = c
}
