package quota

import (
	"context"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Resolver — adapter do *Service para a porta de desbloqueio pela leitura
// (RF-15): routing.QuotaResetResolver.
//
// Depois de uma desativação por cota, o routing precisa saber quando a janela
// esgotada renova de verdade. O Resolver lê a cota da chave na API de uso
// (sempre leitura nova — nunca a fotografia reaproveitada, que pode ser mais
// antiga que o erro) e aplica BlockedReset com o relógio do próprio serviço:
// entre as janelas esgotadas, a renovação mais tardia.
//
// Falha de leitura (provedor sem leitor, auth recusada, rede, chave não
// carregada) vira ok=false — a decisão provisória do routing fica valendo.
// =============================================================================

// Compile-time assertion: o Resolver satisfaz a porta consumer-side do routing.
var _ routing.QuotaResetResolver = (*Resolver)(nil)

// Resolver adapta o Service à porta routing.QuotaResetResolver.
type Resolver struct {
	service *Service
}

// NewResolver monta o adapter sobre o mesmo serviço da leitura do painel.
func NewResolver(s *Service) *Resolver {
	return &Resolver{service: s}
}

// ResolveExhaustedReset lê a cota da chave e devolve a renovação mais tardia
// entre as janelas esgotadas (UsedPct >= 100 e renovação futura). ok=false
// quando a leitura falha ou nenhuma janela está esgotada.
func (r *Resolver) ResolveExhaustedReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (time.Time, bool) {
	if r == nil || r.service == nil {
		return time.Time{}, false
	}
	snap, err := r.service.ReadKeyByID(ctx, orgID, keyID)
	if err != nil {
		return time.Time{}, false
	}
	return snap.BlockedReset(r.service.now())
}
