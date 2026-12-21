package postgres

// Manutenção de usage_rollups (issue #47): watermark de consolidação usado
// pela guarda de lacuna do RollupJob e rebuild histórico one-shot.
//
// REGIÃO: métodos novos vivem neste arquivo (não em usage_repo.go) para
// minimizar conflito com trabalho paralelo na seção de partições/stubs daquele
// arquivo. Nada aqui altera o schema de usage_rollups nem as queries do
// dashboard.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// LastRolledUpClosedHour devolve o bucket horário mais recente já presente em
// usage_rollups para a organização, anterior a `before`. O caller (RollupJob)
// passa a última hora fechada: buckets da hora corrente (parciais) não contam
// como consolidados.
//
// Retorna Timestamptz inválido (NULL) quando não há nenhum rollup anterior —
// sinal para o job agregar a partir da última hora fechada sem pular história.
func (r *UsageLogRepo) LastRolledUpClosedHour(ctx context.Context, orgID int64, before pgtype.Timestamptz) (pgtype.Timestamptz, error) {
	const q = `SELECT max(bucket_hour) FROM usage_rollups WHERE organization_id = $1 AND bucket_hour < $2`
	var maxBucket pgtype.Timestamptz
	if err := r.pool.QueryRow(ctx, q, orgID, before).Scan(&maxBucket); err != nil {
		return pgtype.Timestamptz{}, fmt.Errorf("UsageLogRepo.LastRolledUpClosedHour: %w", err)
	}
	return maxBucket, nil
}

// RebuildRollups reconstrói usage_rollups inteiramente a partir de usage_logs:
// em uma ÚNICA transação, trunca a tabela e reinsere a agregação horária de
// todos os logs com created_at >= since, agrupada pelas mesmas dimensões da PK
// (organization_id, user_id, provider_id, model, bucket_hour). A agregação é
// idêntica à de AggregateHourFromLogs — após o rebuild, rollup e logs batem
// exatamente.
//
// Operação de manutenção one-shot (CLI `aipp --rebuild-rollups`), tipicamente
// para corrigir rollups inflados pelo upsert aditivo antigo ou após restore de
// backup. TRUNCATE exige janela de manutenção: leituras do dashboard veem o
// estado vazio até o commit. Retorna o número de linhas de rollup inseridas.
func (r *UsageLogRepo) RebuildRollups(ctx context.Context, since pgtype.Timestamptz) (int64, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("UsageLogRepo.RebuildRollups begin: %w", err)
	}
	defer tx.Rollback(ctx) // safe: no-op após Commit

	if _, err := tx.Exec(ctx, `TRUNCATE usage_rollups`); err != nil {
		return 0, fmt.Errorf("UsageLogRepo.RebuildRollups truncate: %w", err)
	}

	const q = `
		INSERT INTO usage_rollups (
			organization_id, user_id, provider_id, model, bucket_hour,
			request_count, prompt_tokens, completion_tokens, cached_tokens,
			total_tokens, error_count, total_latency_ms
		)
		SELECT
			organization_id, user_id, provider_id, model,
			date_trunc('hour', created_at) AS bucket_hour,
			COUNT(*)                                   AS request_count,
			COALESCE(SUM(prompt_tokens), 0)            AS prompt_tokens,
			COALESCE(SUM(completion_tokens), 0)        AS completion_tokens,
			COALESCE(SUM(cached_tokens), 0)            AS cached_tokens,
			COALESCE(SUM(total_tokens), 0)             AS total_tokens,
			COUNT(*) FILTER (WHERE status_code >= 400) AS error_count,
			COALESCE(SUM(latency_ms), 0)               AS total_latency_ms
		FROM usage_logs
		WHERE created_at >= $1
		GROUP BY organization_id, user_id, provider_id, model, bucket_hour`
	tag, err := tx.Exec(ctx, q, since)
	if err != nil {
		return 0, fmt.Errorf("UsageLogRepo.RebuildRollups insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("UsageLogRepo.RebuildRollups commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

// RollupRebuildWindow é a janela padrão do rebuild: 90 dias, a retention de
// usage_logs (spec §3.4). Logs mais antigos que a retention não existem mais,
// portanto 90 dias cobre toda a história agregável.
const RollupRebuildWindow = 90 * 24 * time.Hour
