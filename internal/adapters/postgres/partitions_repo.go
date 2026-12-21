// Manutenção de partições da tabela usage_logs (issue #6).
//
// Decisões registradas (DECISIONS.md):
//   - D10: pré-criação de partições por CronJob Kubernetes (não pg_partman) —
//     este pacote fornece a mecânica; quem agenda é o CronJob do chart Helm
//     (deploy/helm/ai-pool/templates/partitions-cronjob.yaml), que chama o CLI
//     `aipp --partitions-maintain`.
//   - D9: retenção de usage_logs por DROP de partição após 90 dias.
//
// Contexto: usage_logs é PARTITION BY RANGE (created_at), partições mensais.
// As migrations criam partições pré-vendidas apenas até 2026-09 + a partição
// DEFAULT. Sem automação, todo INSERT de meses sem partição cai silenciosamente
// na DEFAULT (que cresce sem bound e concentra o custo de varredura).
//
// Semântica do EnsureFuturePartitions: para o mês corrente + monthsAhead, se a
// partição usage_logs_YYYY_MM não existe, criá-la — movendo ANTES da criação
// as rows já caídas na DEFAULT para o período (o CREATE TABLE ... PARTITION OF
// falha quando a DEFAULT contém rows do range novo). A dança roda em UMA
// transação por mês: BEGIN → LOCK TABLE usage_logs_default IN ACCESS EXCLUSIVE
// MODE (bloqueia INSERTs roteados para a DEFAULT durante a dança) → move rows
// do mês para tabela de staging → apaga da DEFAULT → CREATE PARTITION →
// reinsere do staging (mesmos ids, OVERRIDING SYSTEM VALUE) → COMMIT. Rows de
// meses FORA da lista permanecem na DEFAULT (por desenho).
//
// Semântica do DropOldPartitions: enumera as partições filhas de usage_logs
// via pg_partition_tree e derrupa as cujo fim do intervalo ≤ now-retention.
// usage_logs_default NUNCA é derrupada. Além do DROP, purga rows órfãs da
// DEFAULT com created_at anterior à janela de retenção (rows que caíram na
// DEFAULT por falta de partição e nunca migraram).
//
// O arquivo é novo e não move código da região de rollups de usage_repo.go
// (editada em paralelo por outra rodada); os stubs em comentário viram
// referência a este arquivo.
package postgres

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// partitionNamePrefix é o prefixo canônico das partições mensais de
// usage_logs (mesma convenção das migrations: usage_logs_YYYY_MM).
const partitionNamePrefix = "usage_logs_"

// partitionTableNameRe reconhece nomes de partições mensais na convenção
// usage_logs_YYYY_MM. Nomes fora da convenção (exceto a DEFAULT) JAMAIS são
// derrupados — ficam listados em PartitionDropResult.Skipped para revisão.
var partitionTableNameRe = regexp.MustCompile(`^usage_logs_(\d{4})_(\d{2})$`)

// partitionStagingTable é a tabela de rascunho usada pela dança da DEFAULT.
// Vive apenas dentro da transação (criada e derrubada no mesmo tx). O nome é
// fixo porque o CronJob roda com concurrencyPolicy: Forbid e o LOCK EXCLUSIVE
// serializa qualquer manutenção manual concorrente no mesmo período.
const partitionStagingTable = partitionNamePrefix + "maint_staging"

// PartitionEnsureResult resume uma rodada de EnsureFuturePartitions.
type PartitionEnsureResult struct {
	// Created contém os nomes das partições criadas nesta rodada.
	Created []string
	// AlreadyExist contém as partições do período que já existiam
	// (idempotência: rodada seguinte não as recria).
	AlreadyExist []string
	// RowsMoved é o total de rows migradas da DEFAULT para partições criadas.
	RowsMoved int64
}

// PartitionDropResult resume uma rodada de DropOldPartitions.
type PartitionDropResult struct {
	// Dropped contém os nomes das partições derrupadas (retenção).
	Dropped []string
	// Skipped contém partições filhas com nome fora da convenção
	// usage_logs_YYYY_MM — jamais derrupadas sem revisão humana.
	Skipped []string
	// RowsPurged é o total de rows apagadas da DEFAULT por retenção
	// (created_at < now-retentionDays).
	RowsPurged int64
}

// EnsureFuturePartitions garante a existência das partições mensais de
// usage_logs para o mês corrente (UTC) + monthsAhead meses seguintes.
// Idempotente: partições já existentes são apenas contabilizadas. Retorna o
// resumo da rodada (criadas / já existentes / rows movidas da DEFAULT).
func (r *UsageLogRepo) EnsureFuturePartitions(ctx context.Context, monthsAhead int) (PartitionEnsureResult, error) {
	res := PartitionEnsureResult{
		Created:      []string{},
		AlreadyExist: []string{},
	}
	if monthsAhead < 0 {
		monthsAhead = 0
	}
	now := time.Now().UTC()
	baseYear, baseMonth := now.Year(), int(now.Month())

	for offset := 0; offset <= monthsAhead; offset++ {
		// time.Month(baseMonth+offset) normaliza overflow (mês 13 → jan do ano seguinte).
		monthStart := time.Date(baseYear, time.Month(baseMonth+offset), 1, 0, 0, 0, 0, time.UTC)
		monthEnd := monthStart.AddDate(0, 1, 0)
		name := partitionTableName(monthStart)

		exists, err := r.partitionExists(ctx, name)
		if err != nil {
			return res, fmt.Errorf("UsageLogRepo.EnsureFuturePartitions check %s: %w", name, err)
		}
		if exists {
			res.AlreadyExist = append(res.AlreadyExist, name)
			continue
		}

		moved, err := r.createPartitionFromDefault(ctx, name, monthStart, monthEnd)
		if err != nil {
			return res, fmt.Errorf("UsageLogRepo.EnsureFuturePartitions create %s: %w", name, err)
		}
		res.Created = append(res.Created, name)
		res.RowsMoved += moved
	}
	return res, nil
}

// DropOldPartitions aplica a retenção de usage_logs (D9): derrupa as partições
// mensais cujo fim de intervalo ≤ now-retentionDays e purga da DEFAULT as rows
// com created_at anterior à janela. usage_logs_default jamais é derrupada.
func (r *UsageLogRepo) DropOldPartitions(ctx context.Context, retentionDays int) (PartitionDropResult, error) {
	res := PartitionDropResult{
		Dropped: []string{},
		Skipped: []string{},
	}
	// Retenção < 1 dia derrubaria partições do mês fechado imediatamente;
	// config.Validate já rejeita, aqui é defesa em profundidade.
	if retentionDays < 1 {
		return res, fmt.Errorf("UsageLogRepo.DropOldPartitions: retentionDays deve ser >= 1 (recebido %d)", retentionDays)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)

	// Enumera as partições filhas de usage_logs EXCETO a DEFAULT, que é
	// resolvida por nome e protegida em dobro no filtro. pg_inherits (e não
	// pg_partition_tree) para independência de versão: o nome da última
	// coluna da tree function variou entre builds (depth/level). Não há
	// sub-partições — filhas diretas = todas as partições.
	const qChildren = `
		SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class parent ON parent.oid = i.inhparent
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE parent.relname = 'usage_logs' AND c.relname <> 'usage_logs_default'`
	rows, err := r.pool.Query(ctx, qChildren)
	if err != nil {
		return res, fmt.Errorf("UsageLogRepo.DropOldPartitions list: %w", err)
	}
	children := make([]string, 0, 8)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return res, fmt.Errorf("UsageLogRepo.DropOldPartitions scan: %w", err)
		}
		children = append(children, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, fmt.Errorf("UsageLogRepo.DropOldPartitions rows: %w", err)
	}
	rows.Close()

	for _, name := range children {
		end, ok := partitionIntervalEnd(name)
		if !ok {
			// Nome fora da convenção: NUNCA derrupa (proteção contra DROP errado).
			res.Skipped = append(res.Skipped, name)
			continue
		}
		// Dropa somente quando o fim do intervalo coube inteiro na janela
		// de retenção: fim do mês ≤ cutoff.
		if !end.After(cutoff) {
			// Identificador validado pela regex — sem input externo neste caminho.
			if _, err := r.pool.Exec(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
				return res, fmt.Errorf("UsageLogRepo.DropOldPartitions drop %s: %w", name, err)
			}
			res.Dropped = append(res.Dropped, name)
		}
	}

	// Purga órfãs da DEFAULT: rows que caíram fora de qualquer partição e
	// ultrapassaram a janela de retenção. Placeholder, nunca concatenação.
	tag, err := r.pool.Exec(ctx, "DELETE FROM usage_logs_default WHERE created_at < $1", cutoff)
	if err != nil {
		return res, fmt.Errorf("UsageLogRepo.DropOldPartitions purge default: %w", err)
	}
	res.RowsPurged = tag.RowsAffected()
	return res, nil
}

// partitionTableName devolve o nome canônico da partição mensal que contém t:
// usage_logs_YYYY_MM (UTC).
func partitionTableName(monthStart time.Time) string {
	return fmt.Sprintf("%s%04d_%02d", partitionNamePrefix, monthStart.Year(), int(monthStart.Month()))
}

// partitionExists checa a existência da tabela no schema corrente via catálogo
// (to_regclass devolve NULL quando não existe — sem error handling frágil).
func (r *UsageLogRepo) partitionExists(ctx context.Context, name string) (bool, error) {
	const q = `SELECT to_regclass(current_schema() || '.' || $1) IS NOT NULL`
	var exists bool
	if err := r.pool.QueryRow(ctx, q, name).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// createPartitionFromDefault executa a dança da DEFAULT para um mês:
//
//	BEGIN
//	  LOCK TABLE usage_logs_default IN ACCESS EXCLUSIVE MODE
//	  -- move rows do mês para staging e apaga da DEFAULT
//	  CREATE TABLE <staging> (LIKE usage_logs INCLUDING DEFAULTS)
//	  INSERT INTO <staging> SELECT * FROM usage_logs_default WHERE created_at em [start,end)
//	  DELETE FROM usage_logs_default WHERE created_at em [start,end)
//	  CREATE TABLE <partição> PARTITION OF usage_logs FOR VALUES FROM (start) TO (end)
//	  INSERT INTO usage_logs OVERRIDING SYSTEM VALUE SELECT * FROM <staging>
//	  DROP TABLE <staging>
//	COMMIT
//
// O ACCESS EXCLUSIVE impede que INSERTs roteados para a DEFAULT corram durante
// a dança; quem chega enquanto ela acontece espera e segue o fluxo normal.
// Se qualquer passo falha, o rollback devolve a DEFAULT exatamente como estava.
func (r *UsageLogRepo) createPartitionFromDefault(ctx context.Context, name string, start, end time.Time) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // safe: no-op após Commit

	if _, err := tx.Exec(ctx, "LOCK TABLE usage_logs_default IN ACCESS EXCLUSIVE MODE"); err != nil {
		return 0, fmt.Errorf("lock default: %w", err)
	}

	// Staging com a MESMA lista/ordem de colunas de usage_logs (a DEFAULT
	// herda as colunas da particionada) — SELECT * é estável por construção.
	if _, err := tx.Exec(ctx, "CREATE TABLE "+partitionStagingTable+" (LIKE usage_logs INCLUDING DEFAULTS)"); err != nil {
		return 0, fmt.Errorf("create staging: %w", err)
	}

	// Move para staging (conta) e apaga da DEFAULT (confere contagem).
	tag, err := tx.Exec(ctx,
		"INSERT INTO "+partitionStagingTable+" SELECT * FROM usage_logs_default WHERE created_at >= $1 AND created_at < $2",
		start, end)
	if err != nil {
		return 0, fmt.Errorf("stage rows: %w", err)
	}
	moved := tag.RowsAffected()

	tag, err = tx.Exec(ctx, "DELETE FROM usage_logs_default WHERE created_at >= $1 AND created_at < $2", start, end)
	if err != nil {
		return 0, fmt.Errorf("delete staged rows: %w", err)
	}
	if deleted := tag.RowsAffected(); deleted != moved {
		return 0, fmt.Errorf("movimentação inconsistente na DEFAULT: moved=%d deleted=%d", moved, deleted)
	}

	// Agora que a DEFAULT não tem rows do período (dentro do mesmo snapshot da
	// transação), o CREATE TABLE ... PARTITION OF é aceito pelo PostgreSQL.
	// Os bounds são literais ISO construídos de time.Time UTC computados —
	// não há input externo; placeholders não são permitidos em partition bound.
	ddl := fmt.Sprintf(
		"CREATE TABLE %s PARTITION OF usage_logs FOR VALUES FROM ('%s') TO ('%s')",
		name, formatPartitionBound(start), formatPartitionBound(end),
	)
	if _, err := tx.Exec(ctx, ddl); err != nil {
		return 0, fmt.Errorf("create partition: %w", err)
	}

	// Reinsere PRESERVANDO os ids originais (GENERATED ALWAYS exige
	// OVERRIDING SYSTEM VALUE para aceitar id explícito). Rotas direto pelo
	// pai: o PostgreSQL encaminha para a partição recém-criada.
	tag, err = tx.Exec(ctx, "INSERT INTO usage_logs OVERRIDING SYSTEM VALUE SELECT * FROM "+partitionStagingTable)
	if err != nil {
		return 0, fmt.Errorf("reinsert staged rows: %w", err)
	}
	if reinserted := tag.RowsAffected(); reinserted != moved {
		return 0, fmt.Errorf("reinserção inconsistente: moved=%d reinserted=%d", moved, reinserted)
	}

	if _, err := tx.Exec(ctx, "DROP TABLE "+partitionStagingTable); err != nil {
		return 0, fmt.Errorf("drop staging: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return moved, nil
}

// partitionIntervalEnd deriva o FIM do intervalo da partição a partir do nome
// na convenção usage_logs_YYYY_MM (meia-noite UTC do mês seguinte). Retorna
// ok=false para nomes fora da convenção — o caller NUNCA derrupa nesses casos.
func partitionIntervalEnd(name string) (time.Time, bool) {
	m := partitionTableNameRe.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	year, errYear := strconv.Atoi(m[1])
	month, errMonth := strconv.Atoi(m[2])
	if errYear != nil || errMonth != nil || month < 1 || month > 12 {
		return time.Time{}, false
	}
	monthStart := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	return monthStart.AddDate(0, 1, 0), true
}

// formatPartitionBound renderiza t no literal aceito pelo partition bound
// (mesmo formato das migrations: 'YYYY-MM-DD 00:00:00+00').
func formatPartitionBound(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05-07")
}
