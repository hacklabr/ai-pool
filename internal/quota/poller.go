package quota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/observability"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Poller — leitura periódica da cota real de todas as chaves (RF-17).
//
// Cada rodada lista as chaves da organização e, para as de provedores ativos
// com leitor, lê a cota — ReadForKey alimenta a view em memória que o painel e a
// escolha de chave consultam. Sobre a leitura, decide:
//
//   - Chave ATIVA com janela esgotada (UsedPct >= 100 e renovação futura) sai
//     do pool ANTES do primeiro erro: TransitionToAutoDisabled com motivo
//     quota_exceeded, a renovação real como data de desbloqueio e os
//     contadores atuais da chave (nunca zerados) → métricas → auditoria →
//     notificação do LRU.
//   - Chave AUTO-DESATIVADA por quota_exceeded ou parse_failed_retry: leitura
//     ainda esgotada → a data de desbloqueio vira a renovação real (motivo
//     quota_exceeded); leitura sem janela esgotada e motivo quota_exceeded →
//     a data vira agora (só se a chave ainda estiver bloqueada), e o
//     agendador de reativação existente devolve a chave no próximo tick.
//   - Qualquer outra razão de desativação (auth_failed, rate_limited,
//     error_threshold, manual), provedor inativo e leitura com erro → NENHUM
//     estado muda. Motivo: no Kimi uma chave comum é recusada no endpoint de
//     uso e ainda assim conversa.
//
// Erro de uma chave nunca derruba a rodada. Multi-réplica: a desativação é CAS
// no repositório (quem chega segundo recebe conflito e só loga); o ajuste
// escreve sempre os mesmos valores.
//
// Lifecycle: inicia no main (`go poller.Start(ctx)`), para no shutdown
// (cancel ctx); a primeira rodada é imediata, como nas outras tarefas
// periódicas. AIPP_QUOTA_POLL_INTERVAL=0 desliga a tarefa no wiring.
// =============================================================================

// Defaults do PollerConfig quando os valores vêm não positivos.
const (
	DefaultPollInterval    = 5 * time.Minute
	DefaultPollConcurrency = 4
)

// auditTriggerQuotaPoll identifica, nos eventos de auditoria, a origem da
// transição: a leitura periódica (e não o fluxo síncrono de erro).
const auditTriggerQuotaPoll = "quota_poll"

// kindLocal marca, nos logs, uma falha de leitura que não é QuotaError
// (provedor não carregado, falha de decifragem) — logo, sem classe do leitor.
const kindLocal = "local"

// PollerConfig ajusta a tarefa periódica.
type PollerConfig struct {
	Interval    time.Duration // entre rodadas (default 5m)
	Concurrency int           // leituras em paralelo por rodada (default 4)
}

// PollerDeps é a porta mínima das operações de estado que o poller precisa —
// mesmas assinaturas de postgres.KeyRepo, que a satisfaz junto com KeySource.
type PollerDeps interface {
	TransitionToAutoDisabled(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, disabledUntil time.Time, errorCount int, consecutiveErrors int, lastErrorHint *string) error
	AdjustAutoDisabled(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, reason domain.KeyDisabledReason, disabledUntil time.Time, lastErrorHint *string) error
}

// PollReport resume uma rodada. Chaves manual_disabled, de provedor inativo
// ou de provedor sem leitor contam só em Skipped; as demais contam em Read e,
// quando algo mudou ou falhou, em exatamente um dos outros campos. Failed
// também cobre a chave cujo provedor não pôde ser carregado (aí sem Read) ou
// cuja gravação de estado falhou depois da leitura.
type PollReport struct {
	Read     int // leituras tentadas (sucessos e falhas)
	Disabled int // chaves ativas desativadas por janela esgotada
	Adjusted int // chaves auto-desativadas com data/motivo corrigidos
	Skipped  int // chaves sem leitura: manual_disabled, provedor inativo ou sem leitor
	Failed   int // chaves com erro: leitura, provedor ou gravação do estado
}

// PollerOption configura o poller (functional options).
type PollerOption func(*Poller)

// WithPollerClock injeta o relógio (testes e reprodutibilidade).
func WithPollerClock(now func() time.Time) PollerOption {
	return func(p *Poller) { p.now = now }
}

// WithPollerReadTimeout acrescenta um teto por leitura de chave, além do
// timeout por chamada que o serviço já aplica. 0 (default) não acrescenta
// teto — vale o do serviço.
func WithPollerReadTimeout(d time.Duration) PollerOption {
	return func(p *Poller) { p.readTimeout = d }
}

// pollCounters isola os contadores Prometheus do poller (mesmo padrão do
// Service): produção aponta para observability; testes substituem.
type pollCounters struct {
	keyDisabled      func(reason string)
	quotaPollDisable func()
}

// Poller é a tarefa periódica de leitura da cota e desativação antecipada.
type Poller struct {
	svc         *Service
	keys        KeySource
	providers   ProviderSource
	deps        PollerDeps
	lru         domain.LRUStore
	auditor     routing.KeyTransitionAuditor
	orgID       domain.OrganizationID
	interval    time.Duration
	concurrency int
	readTimeout time.Duration
	logger      *slog.Logger
	now         func() time.Time
	count       pollCounters
}

// NewPoller cria o poller. lru e auditor são opcionais (nil-safe). Config com
// valores não positivos recebe os defaults.
func NewPoller(
	svc *Service,
	keys KeySource,
	providers ProviderSource,
	deps PollerDeps,
	lru domain.LRUStore,
	auditor routing.KeyTransitionAuditor,
	orgID domain.OrganizationID,
	cfg PollerConfig,
	logger *slog.Logger,
	opts ...PollerOption,
) *Poller {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultPollInterval
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultPollConcurrency
	}
	if logger == nil {
		// Nunca slog.Default(): logger ausente vira descarte explícito.
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	p := &Poller{
		svc:         svc,
		keys:        keys,
		providers:   providers,
		deps:        deps,
		lru:         lru,
		auditor:     auditor,
		orgID:       orgID,
		interval:    cfg.Interval,
		concurrency: cfg.Concurrency,
		logger:      logger,
		now:         time.Now,
		count: pollCounters{
			keyDisabled:      observability.IncKeyDisabled,
			quotaPollDisable: observability.IncQuotaPollDisable,
		},
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Start inicia o loop. Retorna imediatamente; roda até ctx ser cancelado.
// A primeira rodada é imediata (após deploy/restart a view já nasce cheia).
func (p *Poller) Start(ctx context.Context) {
	p.logger.Info("quota poller started",
		"interval", p.interval, "concurrency", p.concurrency, "org_id", p.orgID)
	p.runOnce(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.logger.Info("quota poller stopped")
			return
		case <-ticker.C:
			p.runOnce(ctx)
		}
	}
}

func (p *Poller) runOnce(ctx context.Context) {
	if _, err := p.RunOnce(ctx); err != nil && ctx.Err() == nil {
		// Falha estrutural (ex.: DB indisponível) — loga e aguarda o próximo
		// tick; a tarefa nunca morre por causa de uma rodada ruim.
		p.logger.Warn("quota poll round failed", "err", err)
	}
}

// RunOnce executa uma rodada e devolve o relatório. Erro não-nil quando a
// listagem falha ou o contexto é cancelado antes do fim da rodada — o
// relatório parcial ainda vem preenchido. Falha de uma chave nunca aborta a
// rodada.
func (p *Poller) RunOnce(ctx context.Context) (PollReport, error) {
	keys, err := p.keys.ListAll(ctx, p.orgID)
	if err != nil {
		if ctx.Err() != nil {
			p.logger.Debug("quota poll: ListAll interrupted by shutdown", "err", err)
		} else {
			p.logger.Warn("quota poll: ListAll failed", "err", err)
		}
		return PollReport{}, fmt.Errorf("quota poll: list keys: %w", err)
	}

	// Cache de provedores da rodada: uma consulta por provedor distinto.
	provs := p.loadProviders(ctx, keys)
	reader := p.svc.Reader()

	var (
		report    PollReport
		mu        sync.Mutex
		wg        sync.WaitGroup
		sem       = make(chan struct{}, p.concurrency)
		cancelled bool
	)
	for i := range keys {
		key := keys[i]
		if key.Status == domain.KeyStatusManualDisabled {
			mu.Lock()
			report.Skipped++
			mu.Unlock()
			continue
		}
		pe, ok := provs[key.ProviderID]
		if !ok || pe.err != nil || pe.prov == nil {
			mu.Lock()
			report.Failed++
			mu.Unlock()
			continue
		}
		if !pe.prov.IsActive {
			// Provedor inativo: a chave não está em serviço — nada a ler.
			mu.Lock()
			report.Skipped++
			mu.Unlock()
			continue
		}
		if reader == nil || !reader.Supports(pe.prov.BaseURL) {
			// Provedor sem leitor: não há o que decifrar nem a quem chamar.
			mu.Lock()
			report.Skipped++
			mu.Unlock()
			continue
		}
		if ctx.Err() != nil {
			// Shutdown no meio da rodada: não inicia mais leituras; as em
			// voo terminam (falham rápido) antes de devolver o relatório.
			cancelled = true
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			cancelled = true
		}
		if cancelled {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			outcome := p.processKey(ctx, &key, pe.prov)
			mu.Lock()
			report.record(outcome)
			mu.Unlock()
		}()
	}
	wg.Wait()

	mu.Lock()
	out := report
	mu.Unlock()
	p.logger.Debug("quota poll: round done",
		"read", out.Read, "disabled", out.Disabled, "adjusted", out.Adjusted,
		"skipped", out.Skipped, "failed", out.Failed)
	if cancelled {
		return out, fmt.Errorf("quota poll: round cancelled: %w", ctx.Err())
	}
	return out, nil
}

// providerEntry é o resultado da consulta de um provedor na rodada.
type providerEntry struct {
	prov *domain.Provider
	err  error
}

// errProviderMissing marca um repositório que devolveu (nil, nil).
var errProviderMissing = errors.New("quota poll: provider not found")

// loadProviders consulta cada provedor distinto uma vez por rodada. Falha na
// consulta fica registrada na entrada: as chaves daquele provedor contam como
// falha e não são lidas.
func (p *Poller) loadProviders(ctx context.Context, keys []domain.ProviderKey) map[domain.ID]providerEntry {
	out := make(map[domain.ID]providerEntry)
	for i := range keys {
		pid := keys[i].ProviderID
		if _, done := out[pid]; done {
			continue
		}
		prov, err := p.providers.GetByID(ctx, p.orgID, pid)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				p.logger.Warn("quota poll: provider lookup failed; its keys are unchanged",
					"provider_id", pid, "err", err)
			}
			out[pid] = providerEntry{err: err}
		case prov == nil:
			p.logger.Warn("quota poll: provider lookup returned nothing; its keys are unchanged",
				"provider_id", pid)
			out[pid] = providerEntry{err: errProviderMissing}
		default:
			out[pid] = providerEntry{prov: prov}
		}
	}
	return out
}

// keyOutcome é o resultado do processamento de uma chave lida.
type keyOutcome int

const (
	outcomeRead     keyOutcome = iota // lida; nada a mudar
	outcomeDisabled                   // ativa → auto_disabled (quota_exceeded)
	outcomeAdjusted                   // auto_disabled com data/motivo corrigidos
	outcomeFailed                     // leitura ou gravação falhou
)

// record acumula o resultado de uma chave no relatório.
func (r *PollReport) record(o keyOutcome) {
	r.Read++
	switch o {
	case outcomeDisabled:
		r.Disabled++
	case outcomeAdjusted:
		r.Adjusted++
	case outcomeFailed:
		r.Failed++
	}
}

// processKey lê a cota de uma chave elegível e aplica a decisão sobre o seu
// estado atual. Chamada em paralelo (limitado pelo semáforo da rodada).
func (p *Poller) processKey(ctx context.Context, key *domain.ProviderKey, prov *domain.Provider) keyOutcome {
	now := p.now()
	host := hostOf(prov.BaseURL)

	readCtx := ctx
	if p.readTimeout > 0 {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, p.readTimeout)
		defer cancel()
	}
	snap, err := p.svc.ReadForKey(readCtx, p.orgID, key)
	if err != nil {
		// O serviço já contou a métrica e avisou; a chave fica exatamente
		// como está. O erro não é logado aqui: um leitor com bug poderia
		// embutir a chave no texto.
		kind := kindLocal
		if k, ok := domain.QuotaErrorKindOf(err); ok {
			kind = string(k)
		}
		p.logger.Debug("quota poll: read failed; key unchanged",
			"key_id", key.ID, "host", host, "kind", kind)
		return outcomeFailed
	}

	reset, blocked := snap.BlockedReset(now)
	switch {
	case key.Status == domain.KeyStatusEnabled && blocked:
		return p.disable(ctx, key, host, snap, reset)
	case key.Status == domain.KeyStatusAutoDisabled && isQuotaReason(key.DisabledReason):
		if blocked {
			// Ainda esgotada: a data provisória vira a renovação real — a menos
			// que já seja exatamente essa. Sem esta checagem cada rodada
			// reescrevia a mesma data e acrescentava um evento de auditoria por
			// chave, para sempre.
			if adjustmentIsNoop(key, reset) {
				p.logger.Debug("quota poll: disabled_until already matches the real reset; nothing to adjust",
					"key_id", key.ID, "host", host)
				return outcomeRead
			}
			return p.adjust(ctx, key, host, snap, reset, false)
		}
		if *key.DisabledReason == domain.ReasonQuotaExceeded {
			// Janela renovada: a chave volta agora, pelo agendador existente —
			// mas só se ainda estiver bloqueada. Com a data já vencida o
			// agendador a devolve em ≤ 30 s; reescrever "agora" seria uma
			// gravação e um evento de auditoria por rodada, sem efeito.
			if key.DisabledUntil != nil && !key.DisabledUntil.After(now) {
				p.logger.Debug("quota poll: window renewed but key already due; left to the reactivation scheduler",
					"key_id", key.ID, "host", host)
				return outcomeRead
			}
			return p.adjust(ctx, key, host, snap, now, true)
		}
	}
	return outcomeRead
}

// isQuotaReason diz se a chave auto-desativada está sob uma razão que a
// leitura da cota pode corrigir: cota esgotada (data a refinar ou revogar) ou
// espera progressiva após falha de parse (a leitura pode revelar a janela
// esgotada). As demais razões nunca são tocadas pelo poller.
func isQuotaReason(reason *domain.KeyDisabledReason) bool {
	if reason == nil {
		return false
	}
	return *reason == domain.ReasonQuotaExceeded || *reason == domain.ReasonParseFailedRetry
}

// adjustTolerance é a folga de comparação entre a data armazenada e a renovação
// lida: o banco guarda microssegundos e o provedor informa segundos, então a
// igualdade exata não sobrevive a uma viagem de ida e volta.
const adjustTolerance = time.Second

// adjustmentIsNoop diz se o ajuste para a renovação real não mudaria nada:
// o motivo já é quota_exceeded e a data armazenada é essa mesma renovação
// (dentro da tolerância). Espelha a regra do corretor de desbloqueio do
// routing, para que os dois caminhos não gerem gravações repetidas na mesma
// chave. Motivo parse_failed_retry nunca é no-op — vira quota_exceeded.
func adjustmentIsNoop(key *domain.ProviderKey, reset time.Time) bool {
	if key.DisabledReason == nil || *key.DisabledReason != domain.ReasonQuotaExceeded || key.DisabledUntil == nil {
		return false
	}
	d := key.DisabledUntil.Sub(reset)
	if d < 0 {
		d = -d
	}
	return d <= adjustTolerance
}

// disable tira do pool uma chave ativa cuja janela esgotou. Os contadores
// atuais da chave são repassados como estão — a desativação antecipada não
// nasce de erro e não pode inventar nem zerar contagem.
func (p *Poller) disable(ctx context.Context, key *domain.ProviderKey, host string, snap domain.QuotaSnapshot, reset time.Time) keyOutcome {
	hint := rfc3339(reset)
	if err := p.deps.TransitionToAutoDisabled(ctx, p.orgID, key.ID, domain.ReasonQuotaExceeded,
		reset, key.ErrorCount, key.ConsecutiveErrors, &hint); err != nil {
		p.logger.Warn("quota poll: TransitionToAutoDisabled failed", "key_id", key.ID, "host", host, "err", err)
		return outcomeFailed
	}
	p.count.keyDisabled("auto")
	p.count.quotaPollDisable()

	window, _ := exhaustedWindow(snap, reset)
	layer := limitLayerOf(window.Kind)
	p.logger.Info("quota poll: key disabled ahead of first error",
		"key_id", key.ID, "host", host, "disabled_until", reset,
		"limit_layer", layer, "source", snap.Source)

	// Efeitos de uma transição já persistida não dependem do contexto da
	// rodada: seguem mesmo se o shutdown chegar nesse instante.
	sideCtx := context.WithoutCancel(ctx)
	p.audit(sideCtx, key.ID, routing.AuditActionAutoDisable, map[string]any{
		"reason":         string(domain.ReasonQuotaExceeded),
		"trigger":        auditTriggerQuotaPoll,
		"disabled_until": hint,
		"limit_layer":    layer,
		"window_kind":    string(window.Kind), // rótulo cru da janela, para quando a camada for "other"
		"source":         snap.Source,
		"read_at":        rfc3339(snap.ReadAt),
	})
	if p.lru != nil {
		if err := p.lru.OnKeyDisabled(sideCtx, key.ID); err != nil {
			p.logger.Warn("quota poll: LRUStore.OnKeyDisabled failed", "key_id", key.ID, "err", err)
		}
	}
	return outcomeDisabled
}

// adjust corrige motivo e data de desbloqueio de uma chave já auto-desativada
// por cota. renewed=true marca a janela que voltou a ter espaço (data = agora).
func (p *Poller) adjust(ctx context.Context, key *domain.ProviderKey, host string, snap domain.QuotaSnapshot, until time.Time, renewed bool) keyOutcome {
	hint := rfc3339(until)
	if err := p.deps.AdjustAutoDisabled(ctx, p.orgID, key.ID, domain.ReasonQuotaExceeded, until, &hint); err != nil {
		p.logger.Warn("quota poll: AdjustAutoDisabled failed", "key_id", key.ID, "host", host, "err", err)
		return outcomeFailed
	}
	p.logger.Info("quota poll: disabled_until adjusted",
		"key_id", key.ID, "host", host, "disabled_until", until,
		"renewed", renewed, "source", snap.Source)

	meta := map[string]any{
		"trigger":        auditTriggerQuotaPoll,
		"reason":         string(domain.ReasonQuotaExceeded),
		"disabled_until": hint,
		"source":         snap.Source,
		"read_at":        rfc3339(snap.ReadAt),
		"renewed":        renewed,
	}
	if key.DisabledReason != nil {
		meta["previous_reason"] = string(*key.DisabledReason)
	}
	if key.DisabledUntil != nil {
		meta["previous_disabled_until"] = rfc3339(*key.DisabledUntil)
	}
	p.audit(context.WithoutCancel(ctx), key.ID, routing.AuditActionQuotaAdjust, meta)
	return outcomeAdjusted
}

// audit registra o evento de transição (best-effort: falha só loga).
func (p *Poller) audit(ctx context.Context, keyID domain.ID, action string, meta map[string]any) {
	if p.auditor == nil {
		return
	}
	if err := p.auditor.AppendKeyTransition(ctx, p.orgID, keyID, action, meta); err != nil {
		p.logger.Warn("quota poll: audit append failed", "key_id", keyID, "err", err)
	}
}

// limitLayerOf traduz o Kind da janela esgotada para o vocabulário de
// ClassifyLimitLayer (routing.LimitLayer*) — o mesmo que o restante do
// audit_log e key_quota_measurements já usam. Um evento provider_key.auto_disable
// vindo da leitura periódica não pode carregar outro dialeto de camada.
func limitLayerOf(kind domain.QuotaWindowKind) string {
	switch kind {
	case domain.QuotaWindow5h:
		return routing.LimitLayerWindow5h
	case domain.QuotaWindowWeekly:
		return routing.LimitLayerWeekly
	case domain.QuotaWindowMonthly:
		return routing.LimitLayerMonthly
	default:
		return routing.LimitLayerOther
	}
}

// exhaustedWindow devolve a janela esgotada cuja renovação determinou reset
// (o critério de BlockedReset: a renovação mais tardia). ok=false se nenhuma
// casa — não acontece quando blocked=true; o Kind vazio então vira "other".
func exhaustedWindow(snap domain.QuotaSnapshot, reset time.Time) (domain.QuotaWindow, bool) {
	for _, w := range snap.Windows {
		if w.UsedPct != nil && *w.UsedPct >= 100 && w.ResetAt != nil && w.ResetAt.Equal(reset) {
			return w, true
		}
	}
	return domain.QuotaWindow{}, false
}

// rfc3339 formata um instante para a dica da chave e para a auditoria.
func rfc3339(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
