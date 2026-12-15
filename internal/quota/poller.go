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
//     EXCEÇÃO (#72): a desativada por quota_monthly (cota mensal da
//     assinatura) não tem data ajustada — nem para agora, nem para uma
//     renovação lida: a leitura só expõe 5h e 7d, e a data gravada já é a
//     renovação do plano. O agendador a devolve nessa data.
//   - Chave ATIVA cuja conta NÃO tem plano de código (#60, leitura no_plan):
//     na SEGUNDA leitura consecutiva sai do pool sem retorno agendado —
//     ApplyTestStatus(ok=false, até nil) grava auto_disabled + no_plan +
//     disabled_until NULL, então nem o agendador nem a reativação lazy a
//     devolvem. A MESMA regra converte a chave já auto-desativada por
//     quota_exceeded, parse_failed_retry ou quota_monthly com retorno
//     agendado: sem a conversão, o agendador a devolvia ao pool sem plano na
//     data e só duas rodadas depois ela sairia de novo. A chave desativada
//     por no_plan cuja leitura volta ao normal (o plano foi contratado) tem a
//     data ajustada para agora e volta pelo agendador; com a janela esgotada,
//     vira quota_exceeded com a renovação real. O interruptor
//     AIPP_QUOTA_NO_PLAN_DISABLE desliga a desativação e a conversão
//     (WithPollerNoPlanDisable).
//   - Qualquer outra razão de desativação (auth_failed, rate_limited,
//     error_threshold, manual), provedor inativo e leitura com erro → NENHUM
//     estado muda. Motivo: no Kimi uma chave comum é recusada no endpoint de
//     uso e ainda assim conversa.
//
// Erro de uma chave nunca derruba a rodada. Multi-réplica: a desativação por
// cota é CAS no repositório (quem chega segundo recebe conflito e só loga); o
// ajuste escreve sempre os mesmos valores. A desativação por no_plan usa a
// única chamada existente que grava disabled_until NULL (ApplyTestStatus), que
// não tem CAS: antes de escrever, a chave é recarregada e só segue se ainda
// estiver ativa — o que encurta a janela de corrida com um disable manual,
// mas não a elimina (ver disableNoPlan).
//
// Lifecycle: inicia no main (`go poller.Start(ctx)`), para no shutdown
// (cancel ctx); a primeira rodada é imediata, como nas outras tarefas
// periódicas. AIPP_QUOTA_POLL_INTERVAL=0 desliga a tarefa no wiring.
// =============================================================================

// Defaults do PollerConfig quando os valores vêm não positivos.
const (
	DefaultPollInterval    = 5 * time.Minute
	DefaultPollConcurrency = 4

	// noPlanDisableThreshold é quantas leituras CONSECUTIVAS no_plan tiram
	// a chave ativa do pool (#60): uma leitura isolada não basta — o provedor
	// pode responder vazio ou fora do ar num instante —, duas seguidas sim.
	noPlanDisableThreshold = 2
)

// auditTriggerQuotaPoll identifica, nos eventos de auditoria, a origem da
// transição: a leitura periódica (e não o fluxo síncrono de erro).
const auditTriggerQuotaPoll = "quota_poll"

// kindLocal marca, nos logs, uma falha de leitura que não é QuotaError
// (provedor não carregado, falha de decifragem) — logo, sem classe do leitor.
const kindLocal = "local"

// noPlanHint é a dica gravada na chave desativada por no_plan (last_error_hint):
// não há data de liberação, então o texto diz o porquê.
const noPlanHint = "sem plano de código ativo no provedor"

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
	// ApplyTestStatus, com ok=false e disabledUntil nil, é a única chamada do
	// repositório que grava auto_disabled SEM retorno agendado (#60).
	ApplyTestStatus(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, ok bool, reason domain.KeyDisabledReason, disabledUntil *time.Time, lastErrorHint *string) error
}

// PollReport resume uma rodada. Chaves manual_disabled, de provedor inativo
// ou de provedor sem leitor contam só em Skipped; as demais contam em Read e,
// quando algo mudou ou falhou, em exatamente um dos outros campos. Failed
// também cobre a chave cujo provedor não pôde ser carregado (aí sem Read) ou
// cuja gravação de estado falhou depois da leitura.
type PollReport struct {
	Read     int // leituras tentadas (sucessos e falhas)
	Disabled int // chaves desativadas por janela esgotada ou sem plano de código, incluindo a conversão de quota_exceeded/parse_failed_retry/quota_monthly para no_plan
	Adjusted int // chaves auto-desativadas com data/motivo corrigidos ou devolvidas (plano de volta)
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

// WithPollerNoPlanDisable liga (default) ou desliga a desativação automática
// pela leitura no_plan (#60) — o interruptor AIPP_QUOTA_NO_PLAN_DISABLE. Só
// a desativação é desligada: a devolução da chave quando o plano volta, e as
// proteções de ativação (reativação manual, teste), continuam valendo.
func WithPollerNoPlanDisable(enabled bool) PollerOption {
	return func(p *Poller) { p.noPlanDisable = enabled }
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
	// noPlanDisable é o interruptor da desativação automática por "conta sem
	// plano de código" (#60); ligado por default (WithPollerNoPlanDisable).
	noPlanDisable bool
	// noPlanMu guarda noPlanStreak: leituras no_plan CONSECUTIVAS por chave
	// ativa. Qualquer outro resultado (leitura normal ou outro erro) zera a
	// contagem da chave; a desativação concluída também. O mapa só contém
	// chaves com contagem pendente — nunca cresce com o número de rodadas.
	// A contagem vive em memória: um restart a perde e a chave sem plano
	// precisa de mais duas rodadas para sair do pool — aceitável, o poller
	// volta a rodar imediatamente após o deploy.
	noPlanMu     sync.Mutex
	noPlanStreak map[domain.ID]int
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
		noPlanDisable: true,
		noPlanStreak:  make(map[domain.ID]int),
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
	outcomeDisabled                   // ativa → auto_disabled (quota_exceeded ou no_plan)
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
	if !noPlanCountable(key) {
		// Chave fora da regra do "sem plano" (manual, auth_failed, já no_plan…)
		// não carrega contagem: se um dia ficar elegível, começa do zero.
		p.forgetNoPlan(key.ID)
	}

	readCtx := ctx
	if p.readTimeout > 0 {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, p.readTimeout)
		defer cancel()
	}
	snap, err := p.svc.ReadForKey(readCtx, p.orgID, key)
	if err != nil {
		var qe *domain.QuotaError
		if errors.As(err, &qe) && qe.Kind == domain.QuotaErrNoPlan {
			// "Conta sem plano de código" (#60): caso positivo, com regra
			// própria — as demais classes de erro não mudam nada.
			return p.noPlanRead(ctx, key, host, now, qe)
		}
		p.forgetNoPlan(key.ID)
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
	// Leitura normal: encerra qualquer sequência de "sem plano"…
	p.forgetNoPlan(key.ID)

	reset, blocked := snap.BlockedReset(now)
	switch {
	case key.Status == domain.KeyStatusEnabled && blocked:
		return p.disable(ctx, key, host, snap, reset)
	case key.Status == domain.KeyStatusAutoDisabled && isNoPlanReason(key.DisabledReason):
		if blocked {
			// O plano voltou, mas com a janela esgotada: a chave vira
			// quota_exceeded com a renovação real — mesmo tratamento da espera
			// progressiva após falha de parse — e o agendador a devolve na data.
			return p.adjust(ctx, key, host, snap, reset, false, domain.ReasonQuotaExceeded)
		}
		// Plano de volta com folga: a chave volta agora, pelo agendador.
		return p.releaseNoPlan(ctx, key, host, snap, now)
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
			return p.adjust(ctx, key, host, snap, reset, false, domain.ReasonQuotaExceeded)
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
			return p.adjust(ctx, key, host, snap, now, true, domain.ReasonQuotaExceeded)
		}
	}
	// quota_monthly (#72) e os demais motivos caem aqui: a leitura não diz
	// nada sobre a cota mensal da assinatura, então nenhuma data muda.
	if key.Status == domain.KeyStatusAutoDisabled && isMonthlyQuotaReason(key.DisabledReason) {
		p.logger.Debug("quota poll: monthly plan quota; disabled_until is the plan renewal and is left as is",
			"key_id", key.ID, "host", host)
	}
	return outcomeRead
}

// -----------------------------------------------------------------------------
// Conta sem plano de código (#60)
// -----------------------------------------------------------------------------

// noPlanRead trata a leitura "conta sem plano de código" de uma chave. Só
// contam as chaves elegíveis (noPlanCountable): a ATIVA, que sai do pool na
// segunda leitura CONSECUTIVA, e a auto-desativada por cota/espera de parse
// (ou cota mensal, #72), que na mesma contagem é CONVERTIDA antes do retorno
// agendado — o agendador não a devolve mais ao pool sem plano. Qualquer outro
// caso (chave já no_plan, outros motivos, uma leitura só, interruptor
// desligado) não muda nada e conta como falha de leitura — não há fotografia,
// como nas demais classes de erro.
func (p *Poller) noPlanRead(ctx context.Context, key *domain.ProviderKey, host string, now time.Time, qe *domain.QuotaError) keyOutcome {
	if !p.noPlanDisable || !noPlanCountable(key) {
		p.logger.Debug("quota poll: read says no coding plan; key unchanged",
			"key_id", key.ID, "host", host, "kind", string(domain.QuotaErrNoPlan))
		return outcomeFailed
	}
	streak := p.bumpNoPlan(key.ID)
	p.logger.Debug("quota poll: read says no coding plan",
		"key_id", key.ID, "host", host, "kind", string(domain.QuotaErrNoPlan), "consecutive", streak)
	if streak < noPlanDisableThreshold {
		return outcomeFailed
	}
	return p.disableNoPlan(ctx, key, host, now, streak, qe)
}

// noPlanCountable diz se a chave acumula leituras no_plan consecutivas: ativa
// (desativação) ou auto-desativada por cota/espera de parse (conversão antes
// do retorno agendado) — inclusive a cota mensal da assinatura (#72): sem a
// conversão, o agendador a devolvia ao pool sem plano na renovação. Chave já
// no_plan, manual_disabled e os demais motivos (auth_failed, rate_limited,
// error_threshold) nunca entram na regra.
func noPlanCountable(key *domain.ProviderKey) bool {
	if key.Status == domain.KeyStatusEnabled {
		return true
	}
	return key.Status == domain.KeyStatusAutoDisabled && noPlanConvertibleReason(key.DisabledReason)
}

// noPlanTargetState diz se a chave, NO ESTADO ATUAL (recarregado), pode ser
// gravada como no_plan: ativa, ou auto-desativada por cota/espera de parse
// (ou cota mensal, #72). Qualquer outro estado — manual_disabled,
// auth_failed, rate_limited, error_threshold — é respeitado: a guarda não
// sobrescreve a decisão de outro caminho tomada durante a rodada.
func noPlanTargetState(key *domain.ProviderKey) bool {
	if key.Status == domain.KeyStatusEnabled {
		return true
	}
	return key.Status == domain.KeyStatusAutoDisabled && noPlanConvertibleReason(key.DisabledReason)
}

// noPlanConvertibleReason reúne os motivos cuja chave com retorno agendado
// vira no_plan quando a conta fica sem plano de código: os que a leitura
// corrige (isQuotaReason) e a cota mensal da assinatura (isMonthlyQuotaReason).
func noPlanConvertibleReason(reason *domain.KeyDisabledReason) bool {
	return isQuotaReason(reason) || isMonthlyQuotaReason(reason)
}

// disableNoPlan grava a chave como auto_disabled + no_plan, SEM retorno
// agendado (#60): ApplyTestStatus(ok=false, até nil) zera disabled_until —
// nem o agendador nem a reativação lazy a devolvem. Serve para os dois casos:
// a chave ATIVA sem plano e a CONVERSÃO da chave auto-desativada por
// cota/espera de parse cujo retorno estava agendado (a listagem mostrava
// quota_exceeded com data; sem a conversão o agendador a devolvia ao pool sem
// plano e só duas rodadas depois ela sairia de novo).
//
// ApplyTestStatus é a única chamada do repositório com esse efeito, mas não
// tem CAS: por isso a chave é recarregada e o estado ATUAL decide. Já está
// no_plan → nada a fazer (idempotente, inclusive entre réplicas); está ativa
// ou auto-desativada por cota/espera → grava; mudou para outro motivo
// (manual, auth…) → respeita e não escreve. A auditoria leva o motivo e a
// data anteriores (quando houver), do estado recarregado. Os contadores de
// erro não são tocados por ApplyTestStatus. A sequência de leituras é zerada:
// se a chave voltar a ser elegível e o plano continuar ausente, são outras
// duas leituras.
func (p *Poller) disableNoPlan(ctx context.Context, key *domain.ProviderKey, host string, now time.Time, streak int, qe *domain.QuotaError) keyOutcome {
	fresh, gerr := p.keys.GetByID(ctx, p.orgID, key.ID)
	if gerr != nil || fresh == nil {
		p.logger.Warn("quota poll: reload before no_plan disable failed; key unchanged",
			"key_id", key.ID, "host", host, "err", gerr)
		return outcomeFailed
	}
	if fresh.Status == domain.KeyStatusAutoDisabled && isNoPlanReason(fresh.DisabledReason) {
		// Já convertida (outra réplica ou uma rodada anterior): nada a fazer.
		p.logger.Debug("quota poll: key already disabled for no_plan; nothing to do",
			"key_id", key.ID, "host", host)
		p.forgetNoPlan(key.ID)
		return outcomeRead
	}
	if !noPlanTargetState(fresh) {
		p.logger.Debug("quota poll: status changed during the round; left as is",
			"key_id", key.ID, "host", host, "status", string(fresh.Status))
		return outcomeFailed
	}

	hint := noPlanHint
	if werr := p.deps.ApplyTestStatus(ctx, p.orgID, key.ID, false, domain.ReasonNoPlan, nil, &hint); werr != nil {
		p.logger.Warn("quota poll: ApplyTestStatus(no_plan) failed",
			"key_id", key.ID, "host", host, "err", werr)
		return outcomeFailed
	}
	p.forgetNoPlan(key.ID)
	p.count.keyDisabled("auto")

	p.logger.Info("quota poll: key disabled: no coding plan",
		"key_id", key.ID, "host", host, "source", qe.Source, "consecutive", streak,
		"previous_status", string(fresh.Status))

	// Efeitos de uma transição já persistida não dependem do contexto da
	// rodada: seguem mesmo se o shutdown chegar nesse instante.
	sideCtx := context.WithoutCancel(ctx)
	meta := map[string]any{
		"reason":      string(domain.ReasonNoPlan),
		"trigger":     auditTriggerQuotaPoll,
		"source":      qe.Source,
		"read_at":     rfc3339(now), // leitura com erro não tem ReadAt: vale o relógio do poller
		"consecutive": streak,
	}
	if fresh.DisabledReason != nil {
		meta["previous_reason"] = string(*fresh.DisabledReason)
	}
	if fresh.DisabledUntil != nil {
		meta["previous_disabled_until"] = rfc3339(*fresh.DisabledUntil)
	}
	p.audit(sideCtx, key.ID, routing.AuditActionAutoDisable, meta)
	if p.lru != nil {
		if lerr := p.lru.OnKeyDisabled(sideCtx, key.ID); lerr != nil {
			p.logger.Warn("quota poll: LRUStore.OnKeyDisabled failed", "key_id", key.ID, "err", lerr)
		}
	}
	return outcomeDisabled
}

// releaseNoPlan devolve ao pool a chave desativada por no_plan cuja leitura
// voltou ao normal COM folga — o plano foi contratado (ou voltou a responder):
// a data de desbloqueio vira agora e o agendador de reativação existente a
// devolve no próximo tick, com o motivo no_plan até lá (não é cota esgotada).
// A leitura com janela esgotada não chega aqui: vira quota_exceeded com a
// renovação real (processKey). Com a data já vencida (ajuste anterior ainda
// não consumido) nada é reescrito.
func (p *Poller) releaseNoPlan(ctx context.Context, key *domain.ProviderKey, host string, snap domain.QuotaSnapshot, now time.Time) keyOutcome {
	if key.DisabledUntil != nil && !key.DisabledUntil.After(now) {
		p.logger.Debug("quota poll: coding plan is back but key already due; left to the reactivation scheduler",
			"key_id", key.ID, "host", host)
		return outcomeRead
	}
	return p.adjust(ctx, key, host, snap, now, true, domain.ReasonNoPlan)
}

// bumpNoPlan acrescenta uma leitura no_plan à sequência da chave e devolve o
// tamanho atual.
func (p *Poller) bumpNoPlan(keyID domain.ID) int {
	p.noPlanMu.Lock()
	defer p.noPlanMu.Unlock()
	p.noPlanStreak[keyID]++
	return p.noPlanStreak[keyID]
}

// forgetNoPlan encerra a sequência de leituras no_plan da chave (resultado
// diferente, chave desativada ou fora do pool).
func (p *Poller) forgetNoPlan(keyID domain.ID) {
	p.noPlanMu.Lock()
	delete(p.noPlanStreak, keyID)
	p.noPlanMu.Unlock()
}

// isQuotaReason diz se a chave auto-desativada está sob uma razão que a
// leitura da cota pode corrigir: cota esgotada (data a refinar ou revogar) ou
// espera progressiva após falha de parse (a leitura pode revelar a janela
// esgotada). no_plan tem a entrada própria ao lado (isNoPlanReason), a cota
// mensal da assinatura fica fora de propósito (isMonthlyQuotaReason), e as
// demais razões nunca são tocadas pelo poller.
func isQuotaReason(reason *domain.KeyDisabledReason) bool {
	if reason == nil {
		return false
	}
	return *reason == domain.ReasonQuotaExceeded || *reason == domain.ReasonParseFailedRetry
}

// isMonthlyQuotaReason diz se a chave está desativada por cota mensal da
// assinatura (#72). A data gravada é a renovação do plano — a leitura não a
// enxerga, então o poller não a ajusta (fica fora de isQuotaReason, nem para
// agora nem para uma renovação lida); mas a conta ficar sem plano de código
// continua valendo para ela (conversão para no_plan).
func isMonthlyQuotaReason(reason *domain.KeyDisabledReason) bool {
	return reason != nil && *reason == domain.ReasonQuotaMonthly
}

// isNoPlanReason diz se a chave está fora do pool por não ter plano de código
// (#60) — o único motivo sem data agendada que a leitura normal devolve.
func isNoPlanReason(reason *domain.KeyDisabledReason) bool {
	return reason != nil && *reason == domain.ReasonNoPlan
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
// por cota (reason = quota_exceeded) ou por falta de plano (reason = no_plan,
// #60). renewed=true marca o caso em que a chave volta a ter espaço ou plano
// (data = agora).
func (p *Poller) adjust(ctx context.Context, key *domain.ProviderKey, host string, snap domain.QuotaSnapshot, until time.Time, renewed bool, reason domain.KeyDisabledReason) keyOutcome {
	hint := rfc3339(until)
	if err := p.deps.AdjustAutoDisabled(ctx, p.orgID, key.ID, reason, until, &hint); err != nil {
		p.logger.Warn("quota poll: AdjustAutoDisabled failed", "key_id", key.ID, "host", host, "err", err)
		return outcomeFailed
	}
	p.logger.Info("quota poll: disabled_until adjusted",
		"key_id", key.ID, "host", host, "disabled_until", until,
		"renewed", renewed, "reason", string(reason), "source", snap.Source)

	meta := map[string]any{
		"trigger":        auditTriggerQuotaPoll,
		"reason":         string(reason),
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
