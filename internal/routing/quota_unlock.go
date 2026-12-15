package routing

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Desbloqueio pela leitura da cota real (RF-15).
//
// Toda desativação por cota grava uma data de desbloqueio PROVISÓRIA: a data
// parseada do texto do erro ou, sem data, a espera progressiva. Este corretor
// troca essa data pela renovação real da janela esgotada, lida na API de uso
// do provedor — e a leitura vence: API > texto do erro > espera progressiva.
//
// A leitura NUNCA corre no caminho do request. Schedule ocupa um slot de um
// semáforo (cheio → pula com log de depuração) e resolve em segundo plano com
// contexto próprio (WithoutCancel + timeout). A decisão provisória já
// persistida fica valendo até a correção chegar; falha na leitura, data no
// passado ou acima do teto = nada muda. Erros nunca propagam.
//
// Fora do corretor, por construção: a desativação por cota MENSAL da
// assinatura (domain.ReasonQuotaMonthly, #72). Essa janela não aparece na
// leitura — a API de uso só expõe 5h e 7d —, então a data de retorno já é a
// renovação do plano, e uma resolução que "não acha janela esgotada" não
// diria nada sobre ela. Schedule e ResolveNow recusam o motivo.
//
// Portas consumer-side (o routing não conhece quota.Service nem postgres):
// QuotaResetResolver (adapter: quota.Resolver) e QuotaAdjuster (adapter:
// postgres.KeyRepo.AdjustAutoDisabled).
// =============================================================================

// AuditActionQuotaAdjust: data de desbloqueio de uma chave auto_desativada é
// corrigida pela leitura da cota real (RF-15). Evento próprio, append-only —
// a desativação original (AuditActionAutoDisable) não é reescrita.
const AuditActionQuotaAdjust = "provider_key.quota_adjust"

// triggerQuotaAPI é o valor de audit_log.metadata.trigger do ajuste pela
// leitura (mesmo vocabulário do trigger "auto_disable").
const triggerQuotaAPI = "quota_api"

// Defaults do corretor (ajustáveis por opções).
const (
	defaultQuotaUnlockTimeout  = 8 * time.Second
	defaultQuotaUnlockSlots    = 16
	defaultQuotaUnlockMaxAhead = 35 * 24 * time.Hour
)

// QuotaResetResolver é a porta consumer-side da leitura de cota: devolve a
// renovação mais tardia entre as janelas esgotadas da chave; ok=false quando
// não há janela esgotada, o provedor não tem leitor ou a leitura falhou.
// Satisfeita por *quota.Resolver.
type QuotaResetResolver interface {
	ResolveExhaustedReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (time.Time, bool)
}

// QuotaAdjuster é a porta consumer-side do ajuste da data de desbloqueio de
// uma chave que JÁ está auto_desativada. Satisfeita por postgres.KeyRepo
// (AdjustAutoDisabled).
type QuotaAdjuster interface {
	AdjustAutoDisabled(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, disabledUntil time.Time, lastErrorHint *string) error
}

// QuotaUnlockCorrector corrige, pela leitura da cota real, a data de
// desbloqueio provisória gravada numa desativação por cota.
//
// Thread-safe: o semáforo limita quantas resoluções rodam ao mesmo tempo e
// nenhum outro estado é mutável após a construção.
type QuotaUnlockCorrector struct {
	resolver QuotaResetResolver
	adjuster QuotaAdjuster
	auditor  KeyTransitionAuditor
	logger   *slog.Logger
	timeout  time.Duration
	maxAhead time.Duration
	now      func() time.Time
	slotsN   int
	slots    chan struct{}
}

// QuotaUnlockOption configura o corretor (functional options).
type QuotaUnlockOption func(*QuotaUnlockCorrector)

// WithQuotaUnlockTimeout fixa o tempo máximo de cada resolução em segundo
// plano. Valor não positivo mantém o default.
func WithQuotaUnlockTimeout(d time.Duration) QuotaUnlockOption {
	return func(c *QuotaUnlockCorrector) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithQuotaUnlockSlots fixa quantas resoluções rodam ao mesmo tempo. Valor
// não positivo mantém o default.
func WithQuotaUnlockSlots(n int) QuotaUnlockOption {
	return func(c *QuotaUnlockCorrector) {
		if n > 0 {
			c.slotsN = n
		}
	}
}

// WithQuotaUnlockClock injeta o relógio (testes e reprodutibilidade).
func WithQuotaUnlockClock(fn func() time.Time) QuotaUnlockOption {
	return func(c *QuotaUnlockCorrector) {
		if fn != nil {
			c.now = fn
		}
	}
}

// WithQuotaUnlockMaxAhead fixa o teto de antecedência aceito para a renovação
// informada pelo provedor. Valor não positivo mantém o default.
func WithQuotaUnlockMaxAhead(d time.Duration) QuotaUnlockOption {
	return func(c *QuotaUnlockCorrector) {
		if d > 0 {
			c.maxAhead = d
		}
	}
}

// NewQuotaUnlockCorrector monta o corretor. auditor pode ser nil (sem evento
// de ajuste); resolver e adjuster nil deixam o corretor inerte (no-op).
func NewQuotaUnlockCorrector(
	resolver QuotaResetResolver,
	adjuster QuotaAdjuster,
	auditor KeyTransitionAuditor,
	logger *slog.Logger,
	opts ...QuotaUnlockOption,
) *QuotaUnlockCorrector {
	c := &QuotaUnlockCorrector{
		resolver: resolver,
		adjuster: adjuster,
		auditor:  auditor,
		logger:   logger,
		timeout:  defaultQuotaUnlockTimeout,
		maxAhead: defaultQuotaUnlockMaxAhead,
		now:      time.Now,
		slotsN:   defaultQuotaUnlockSlots,
	}
	if c.logger == nil {
		// Nunca slog.Default(): logger ausente vira descarte explícito.
		c.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	for _, opt := range opts {
		opt(c)
	}
	c.slots = make(chan struct{}, c.slotsN)
	return c
}

// ready reporta se o corretor pode resolver (receiver nil incluso: um
// ponteiro nil guardado numa interface continua sendo no-op).
func (c *QuotaUnlockCorrector) ready() bool {
	return c != nil && c.resolver != nil && c.adjuster != nil
}

// Schedule dispara a resolução em segundo plano e retorna imediatamente.
//
// Nunca bloqueia e nunca entra em pânico: o slot do semáforo é tomado de forma
// não bloqueante (cheio → log de depuração e desiste); a goroutine usa uma
// cópia do contexto do pai sem o cancelamento (WithoutCancel) mais o timeout,
// e recupera qualquer pânico com log de erro — uma goroutine de fundo não
// pode derrubar o processo. No-op sem resolvedor ou sem ajustador, e para o
// motivo quota_monthly (#72): a leitura não vê a cota mensal, não há o que
// corrigir.
func (c *QuotaUnlockCorrector) Schedule(
	parent context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	previousUntil time.Time,
	previousReason domain.KeyDisabledReason,
	layer string,
) {
	if !c.ready() {
		return
	}
	if previousReason == domain.ReasonQuotaMonthly {
		c.logger.Debug("quota unlock: monthly plan quota is not corrected by the quota read; skipping",
			"key_id", keyID, "limit_layer", layer)
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	select {
	case c.slots <- struct{}{}:
	default:
		c.logger.Debug("quota unlock: resolution slots full; skipping",
			"key_id", keyID, "limit_layer", layer)
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), c.timeout)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("quota unlock: background resolution panicked",
					"key_id", keyID, "limit_layer", layer, "panic", fmt.Sprint(r))
			}
			<-c.slots
			cancel()
		}()
		c.ResolveNow(ctx, orgID, keyID, previousUntil, previousReason, layer)
	}()
}

// ResolveNow executa a resolução de forma síncrona (é o que Schedule roda em
// segundo plano).
//
// A renovação devolvida pelo resolvedor só é aceita se estiver no futuro e no
// máximo maxAhead à frente. Aceita e diferente da decisão provisória (data
// OU motivo) → AdjustAutoDisabled(quota_exceeded, data, dica = data RFC3339
// UTC), evento AuditActionQuotaAdjust e um log Info — sempre com key_id apenas.
// Erro do ajustador é logado (Warn) e nunca propagado.
//
// Devolve (data, true) somente quando o ajuste foi aplicado ou seria idêntico
// ao já gravado; (zero, false) em qualquer outro caso — inclusive para o
// motivo quota_monthly (#72), que a leitura não corrige.
func (c *QuotaUnlockCorrector) ResolveNow(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	previousUntil time.Time,
	previousReason domain.KeyDisabledReason,
	layer string,
) (time.Time, bool) {
	if !c.ready() {
		return time.Time{}, false
	}
	if previousReason == domain.ReasonQuotaMonthly {
		c.logger.Debug("quota unlock: monthly plan quota is not corrected by the quota read; skipping",
			"key_id", keyID, "limit_layer", layer)
		return time.Time{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resolved, ok := c.resolver.ResolveExhaustedReset(ctx, orgID, keyID)
	if !ok {
		c.logger.Debug("quota unlock: no exhausted window in quota read",
			"key_id", keyID, "limit_layer", layer)
		return time.Time{}, false
	}

	now := c.now()
	reset := resolved.UTC()
	if !reset.After(now) || reset.Sub(now) > c.maxAhead {
		c.logger.Warn("quota unlock: reset out of range; keeping provisional date",
			"key_id", keyID, "limit_layer", layer, "disabled_until", reset)
		return time.Time{}, false
	}

	// Mesma data e mesmo motivo: nada a corrigir.
	if previousReason == domain.ReasonQuotaExceeded && reset.Equal(previousUntil) {
		return reset, true
	}

	hint := reset.Format(time.RFC3339)
	if err := c.adjuster.AdjustAutoDisabled(ctx, orgID, keyID, domain.ReasonQuotaExceeded, reset, &hint); err != nil {
		c.logger.Warn("quota unlock: adjust failed",
			"key_id", keyID, "limit_layer", layer, "err", err)
		return time.Time{}, false
	}

	c.audit(ctx, orgID, keyID, previousUntil, previousReason, reset, layer)
	c.logger.Info("quota unlock: disabled_until adjusted by quota read",
		"key_id", keyID,
		"limit_layer", layer,
		"previous_disabled_until", previousUntil.UTC().Format(time.RFC3339),
		"disabled_until", reset.Format(time.RFC3339),
	)
	return reset, true
}

// audit registra o ajuste no audit_log (best-effort). Nunca carrega a chave
// do provedor — só motivo, datas e camada do limite.
func (c *QuotaUnlockCorrector) audit(
	ctx context.Context,
	orgID domain.OrganizationID,
	keyID domain.ID,
	previousUntil time.Time,
	previousReason domain.KeyDisabledReason,
	reset time.Time,
	layer string,
) {
	if c.auditor == nil {
		return
	}
	meta := map[string]any{
		"reason":                  string(domain.ReasonQuotaExceeded),
		"previous_reason":         string(previousReason),
		"previous_disabled_until": previousUntil.UTC().Format(time.RFC3339),
		"disabled_until":          reset.Format(time.RFC3339),
		"limit_layer":             layer,
		"trigger":                 triggerQuotaAPI,
	}
	if err := c.auditor.AppendKeyTransition(ctx, orgID, keyID, AuditActionQuotaAdjust, meta); err != nil {
		c.logger.Warn("quota unlock: audit append failed", "key_id", keyID, "err", err)
	}
}
