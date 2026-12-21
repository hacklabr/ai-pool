package usage

import (
	"context"
	"log/slog"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/jackc/pgx/v5/pgtype"
)

// =============================================================================
// RollupJob — goroutine periódica que agrega usage_logs em usage_rollups.
//
// Spec §3.4.2 (semântica corrigida na issue #47):
//   - Cada tick agrega a janela [primeira hora não consolidada, agora) e o
//     UpsertRollups SUBSTITUI os agregados (col = EXCLUDED.col): re-agregar a
//     mesma janela não soma — o bucket final reflete exatamente os usage_logs
//     da janela, independente de quantos ticks o re-escreveram.
//   - Guarda de lacuna: a janela começa na primeira hora SEM rollup
//     (max(bucket_hour) + 1h, watermark via LastRolledUpClosedHour), limitada
//     à última hora fechada. Absorve lag do collector no minuto final da hora
//     fechada e recupera horas perdidas após downtime ≥ 1h.
//   - Rollups alimentam o dashboard com KPI de cached_tokens.
//
// Frequência: tick a cada 1min. A hora corrente (parcial) entra na janela a
// cada tick e é reescrita por substituição conforme novos logs chegam — o
// dashboard vê dados recentes sem esperar a hora virar, sem inflar totais.
//
// Histórico anterior ao primeiro tick não é retro-agregado pelo job: use o CLI
// one-shot `aipp --rebuild-rollups` para reconstruir usage_rollups a partir de
// usage_logs (pós-restore, pós-correção de rollups inflados).
//
// Lifecycle: inicia no main (Start), para no shutdown (cancel ctx).
// =============================================================================

// RollupJobPort é a porta mínima do repositório (para mock).
type RollupJobPort interface {
	AggregateHourFromLogs(ctx context.Context, orgID int64, from, to pgtype.Timestamptz) ([]postgres.RollupRow, error)
	UpsertRollups(ctx context.Context, rows []postgres.RollupRow) error
	// LastRolledUpClosedHour devolve o bucket mais recente já consolidado em
	// usage_rollups anterior a `before` (inválido/NULL se não houver nenhum).
	LastRolledUpClosedHour(ctx context.Context, orgID int64, before pgtype.Timestamptz) (pgtype.Timestamptz, error)
}

// RollupJob roda agregação periódica.
type RollupJob struct {
	repo     RollupJobPort
	orgID    int64
	interval time.Duration
	logger   *slog.Logger
	now      func() time.Time
}

// NewRollupJob cria o job. interval default 1min se <= 0 (agrega a hora
// corrente a cada tick para o dashboard/Meu uso ver dados recentes).
func NewRollupJob(
	repo RollupJobPort,
	orgID int64,
	interval time.Duration,
	logger *slog.Logger,
) *RollupJob {
	if interval <= 0 {
		interval = time.Minute
	}
	return &RollupJob{
		repo:     repo,
		orgID:    orgID,
		interval: interval,
		logger:   logger,
		now:      time.Now,
	}
}

// Start inicia a goroutine. Retorna imediatamente; roda até ctx cancelado.
func (j *RollupJob) Start(ctx context.Context) {
	j.logger.Info("rollup job started", "interval", j.interval, "org_id", j.orgID)
	// Roda uma vez IMEDIATAMENTE para que dados recentes apareçam sem esperar o
	// primeiro tick (importante após deploy/restart e para feedback rápido).
	j.runOnce(ctx)
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			j.logger.Info("rollup job stopped")
			return
		case <-ticker.C:
			j.runOnce(ctx)
		}
	}
}

// RunOnce executa uma rodada de agregação (exposta para testes).
// Agrega a janela [primeira hora não consolidada, agora) — guarda de lacuna
// via LastRolledUpClosedHour, limitada à última hora fechada — e persiste por
// substituição.
func (j *RollupJob) RunOnce(ctx context.Context) error {
	return j.runOnce(ctx)
}

func (j *RollupJob) runOnce(ctx context.Context) error {
	now := j.now().UTC()
	// Início da hora atual = floor(now, 1h).
	currentHourStart := now.Truncate(time.Hour)
	// Início da hora anterior = fechada (pronta para consolidar).
	prevHourStart := currentHourStart.Add(-time.Hour)
	prevHourTS := pgtype.Timestamptz{Time: prevHourStart, Valid: true}

	// Guarda de lacuna (issue #47): começa na primeira hora SEM rollup
	// (watermark + 1h), limitada à última hora fechada — nunca pula a hora
	// fechada (que pode ter recebido logs após o último tick) e nunca
	// re-agrega história já consolidada. Após downtime ≥ 1h, a primeira
	// janela recupera todas as horas faltantes de uma vez.
	from := prevHourTS
	lastClosed, err := j.repo.LastRolledUpClosedHour(ctx, j.orgID, prevHourTS)
	if err != nil {
		j.logger.Warn("rollup: LastRolledUpClosedHour failed", "err", err)
		return err
	}
	if lastClosed.Valid {
		// Buckets são alinhados à hora (date_trunc); a primeira hora sem
		// rollup é a seguinte ao watermark.
		firstMissing := lastClosed.Time.UTC().Truncate(time.Hour).Add(time.Hour)
		if firstMissing.Before(prevHourStart) {
			from = pgtype.Timestamptz{Time: firstMissing, Valid: true}
		}
	}

	// Agrega até AGORA — inclui a hora CORRENTE (parcial). Como UpsertRollups
	// SUBSTITUI os agregados (col = EXCLUDED.col), a hora fechada é reescrita
	// com o total final e a hora corrente é reescrita a cada tick conforme
	// novos logs chegam: o "Meu uso"/dashboard vê dados recentes sem esperar
	// a hora virar e sem inflar totais.
	to := pgtype.Timestamptz{Time: now, Valid: true}

	rows, err := j.repo.AggregateHourFromLogs(ctx, j.orgID, from, to)
	if err != nil {
		j.logger.Warn("rollup: AggregateHourFromLogs failed", "err", err, "from", prevHourStart, "to", now)
		return err
	}
	if len(rows) == 0 {
		// Sem dados na última hora — normal em baixo tráfego.
		return nil
	}
	if err := j.repo.UpsertRollups(ctx, rows); err != nil {
		j.logger.Warn("rollup: UpsertRollups failed", "err", err, "rows", len(rows))
		return err
	}
	// Loga apenas contagem agregada (não tokens individuais — evitar ruído).
	totalReq := int64(0)
	totalCached := int64(0)
	for _, r := range rows {
		totalReq += r.RequestCount
		totalCached += r.CachedTokens
	}
	j.logger.Info("rollup: aggregated", "rows", len(rows), "requests", totalReq, "cached_tokens", totalCached)
	return nil
}
