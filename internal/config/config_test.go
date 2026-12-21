package config

import (
	"strings"
	"testing"
	"time"
)

// TestLoad_UpstreamOverallTimeout valida o teto total opcional: desligado por
// default, configurável com duração positiva e rejeitado quando negativo.
func TestLoad_UpstreamOverallTimeout(t *testing.T) {
	t.Setenv("UPSTREAM_OVERALL_TIMEOUT", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load com default: %v", err)
	}
	if cfg.UpstreamOverallTimeout != 0 {
		t.Errorf("UpstreamOverallTimeout default = %v, want 0 (sem teto)", cfg.UpstreamOverallTimeout)
	}

	t.Setenv("UPSTREAM_OVERALL_TIMEOUT", "45s")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load com override positivo: %v", err)
	}
	if cfg.UpstreamOverallTimeout != 45*time.Second {
		t.Errorf("UpstreamOverallTimeout = %v, want 45s", cfg.UpstreamOverallTimeout)
	}

	t.Setenv("UPSTREAM_OVERALL_TIMEOUT", "-1s")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "UPSTREAM_OVERALL_TIMEOUT") {
		t.Errorf("Load com timeout negativo: err = %v, want erro citando UPSTREAM_OVERALL_TIMEOUT", err)
	}
}

// TestLoad_QuotaDefaults valida os defaults das variáveis da leitura de cota
// (RF-14) quando não definidas.
func TestLoad_QuotaDefaults(t *testing.T) {
	// Valor vazio conta como "não definido" (getduration) — isola o teste do
	// ambiente do desenvolvedor.
	t.Setenv("AIPP_QUOTA_READ_TIMEOUT", "")
	t.Setenv("AIPP_QUOTA_SNAPSHOT_TTL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.QuotaReadTimeout != 8*time.Second {
		t.Errorf("QuotaReadTimeout = %v, want 8s", cfg.QuotaReadTimeout)
	}
	if cfg.QuotaSnapshotTTL != 15*time.Minute {
		t.Errorf("QuotaSnapshotTTL = %v, want 15m", cfg.QuotaSnapshotTTL)
	}
}

// TestLoad_QuotaOverrides valida a leitura das env vars da cota real.
func TestLoad_QuotaOverrides(t *testing.T) {
	t.Setenv("AIPP_QUOTA_READ_TIMEOUT", "3s")
	t.Setenv("AIPP_QUOTA_SNAPSHOT_TTL", "2h")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.QuotaReadTimeout != 3*time.Second {
		t.Errorf("QuotaReadTimeout = %v, want 3s", cfg.QuotaReadTimeout)
	}
	if cfg.QuotaSnapshotTTL != 2*time.Hour {
		t.Errorf("QuotaSnapshotTTL = %v, want 2h", cfg.QuotaSnapshotTTL)
	}
}

// TestValidate_QuotaMustBePositive valida que timeout e TTL da leitura de
// cota precisam ser > 0 (0 desativaria a leitura por engano).
func TestValidate_QuotaMustBePositive(t *testing.T) {
	base := Config{
		LogLevel:  "info",
		LogFormat: "json",
		DevMode:   true,
		// Thresholds de subutilização válidos para isolar o caso testado.
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		KeyWaitCap:                      5 * time.Minute, // teto da fila de espera (#67): zero value é inválido
		// Partitions: retenção válida para isolar o caso testado (#6).
		PartitionsRetentionDays: 90,
		// Corte da escolha pela folga (RF-16): zero value é inválido.
		QuotaSelectSkipPct:   100,
		QuotaPollConcurrency: 4,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("config base deveria ser válida: %v", err)
	}

	zeroTimeout := base
	zeroTimeout.QuotaReadTimeout = 0
	if err := zeroTimeout.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_QUOTA_READ_TIMEOUT") {
		t.Errorf("QuotaReadTimeout=0: err = %v, want erro citando AIPP_QUOTA_READ_TIMEOUT", err)
	}

	negTTL := base
	negTTL.QuotaSnapshotTTL = -time.Minute
	if err := negTTL.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_QUOTA_SNAPSHOT_TTL") {
		t.Errorf("QuotaSnapshotTTL<0: err = %v, want erro citando AIPP_QUOTA_SNAPSHOT_TTL", err)
	}
}

// TestLoad_QuotaSelectDefaults valida os defaults da escolha de chave pela
// folga (RF-16): ligada, com corte em 100% de uso.
func TestLoad_QuotaSelectDefaults(t *testing.T) {
	// Valor vazio conta como "não definido" — isola o teste do ambiente.
	t.Setenv("AIPP_QUOTA_SELECT_ENABLED", "")
	t.Setenv("AIPP_QUOTA_SELECT_SKIP_PCT", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.QuotaSelectEnabled {
		t.Error("QuotaSelectEnabled = false, want true")
	}
	if cfg.QuotaSelectSkipPct != 100 {
		t.Errorf("QuotaSelectSkipPct = %v, want 100", cfg.QuotaSelectSkipPct)
	}
}

// TestLoad_QuotaSelectOverrides valida a leitura das env vars da escolha pela
// folga.
func TestLoad_QuotaSelectOverrides(t *testing.T) {
	t.Setenv("AIPP_QUOTA_SELECT_ENABLED", "false")
	t.Setenv("AIPP_QUOTA_SELECT_SKIP_PCT", "85.5")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.QuotaSelectEnabled {
		t.Error("QuotaSelectEnabled = true, want false")
	}
	if cfg.QuotaSelectSkipPct != 85.5 {
		t.Errorf("QuotaSelectSkipPct = %v, want 85.5", cfg.QuotaSelectSkipPct)
	}
}

// TestValidate_QuotaSelectSkipPctRange valida o corte da escolha pela folga:
// 50..100 inclusive; fora disso a config é rejeitada com o nome da variável.
func TestValidate_QuotaSelectSkipPctRange(t *testing.T) {
	base := Config{
		LogLevel:                        "info",
		LogFormat:                       "json",
		DevMode:                         true,
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		KeyWaitCap:                      5 * time.Minute, // teto da fila de espera (#67): zero value é inválido
		// Partitions: retenção válida para isolar o caso testado (#6).
		PartitionsRetentionDays: 90,
	}
	for _, pct := range []float64{50, 75, 100} {
		ok := base
		ok.QuotaSelectSkipPct = pct
		if err := ok.Validate(); err != nil {
			t.Errorf("QuotaSelectSkipPct=%v: err = %v, want nil", pct, err)
		}
	}
	for _, pct := range []float64{0, 49.99, 100.01, 150} {
		bad := base
		bad.QuotaSelectSkipPct = pct
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_QUOTA_SELECT_SKIP_PCT") {
			t.Errorf("QuotaSelectSkipPct=%v: err = %v, want erro citando AIPP_QUOTA_SELECT_SKIP_PCT", pct, err)
		}
	}
}

// TestLoad_QuotaPollDefaults valida os defaults da leitura periódica (RF-17)
// quando as variáveis não estão definidas.
func TestLoad_QuotaPollDefaults(t *testing.T) {
	t.Setenv("AIPP_QUOTA_POLL_INTERVAL", "")
	t.Setenv("AIPP_QUOTA_POLL_CONCURRENCY", "")
	t.Setenv("AIPP_QUOTA_NO_PLAN_DISABLE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.QuotaPollInterval != 5*time.Minute {
		t.Errorf("QuotaPollInterval = %v, want 5m", cfg.QuotaPollInterval)
	}
	if cfg.QuotaPollConcurrency != 4 {
		t.Errorf("QuotaPollConcurrency = %d, want 4", cfg.QuotaPollConcurrency)
	}
	if !cfg.QuotaNoPlanDisable {
		t.Error("QuotaNoPlanDisable = false, want true (default do #60)")
	}
}

// TestLoad_QuotaPollOverrides valida a leitura das env vars da leitura
// periódica — inclusive o "0" que desliga a tarefa.
func TestLoad_QuotaPollOverrides(t *testing.T) {
	t.Setenv("AIPP_QUOTA_POLL_INTERVAL", "90s")
	t.Setenv("AIPP_QUOTA_POLL_CONCURRENCY", "8")
	t.Setenv("AIPP_QUOTA_NO_PLAN_DISABLE", "false")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.QuotaPollInterval != 90*time.Second {
		t.Errorf("QuotaPollInterval = %v, want 90s", cfg.QuotaPollInterval)
	}
	if cfg.QuotaPollConcurrency != 8 {
		t.Errorf("QuotaPollConcurrency = %d, want 8", cfg.QuotaPollConcurrency)
	}
	if cfg.QuotaNoPlanDisable {
		t.Error("QuotaNoPlanDisable = true, want false (lido do ambiente)")
	}

	t.Setenv("AIPP_QUOTA_NO_PLAN_DISABLE", "true")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load com NO_PLAN_DISABLE=true: %v", err)
	}
	if !cfg.QuotaNoPlanDisable {
		t.Error("QuotaNoPlanDisable = false, want true (lido do ambiente)")
	}

	t.Setenv("AIPP_QUOTA_POLL_INTERVAL", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load com intervalo 0: %v", err)
	}
	if cfg.QuotaPollInterval != 0 {
		t.Errorf("QuotaPollInterval = %v, want 0 (tarefa desligada)", cfg.QuotaPollInterval)
	}

	// Tarefa desligada: a concorrência é irrelevante e não precisa ser válida.
	t.Setenv("AIPP_QUOTA_POLL_CONCURRENCY", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load com intervalo 0 e concorrência 0: %v", err)
	}
	if cfg.QuotaPollConcurrency != 0 {
		t.Errorf("QuotaPollConcurrency = %d, want 0 (lido do ambiente, não validado)", cfg.QuotaPollConcurrency)
	}
}

// TestValidate_QuotaPollConcurrency valida que o paralelismo da leitura
// periódica precisa ser >= 1 SOMENTE quando a tarefa está ligada (0
// travaria a rodada no semáforo); com o intervalo em 0 a tarefa está
// desligada e a concorrência não é validada.
func TestValidate_QuotaPollConcurrency(t *testing.T) {
	base := Config{
		LogLevel:                        "info",
		LogFormat:                       "json",
		DevMode:                         true,
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		KeyWaitCap:                      5 * time.Minute, // teto da fila de espera (#67): zero value é inválido
		// Partitions: retenção válida para isolar o caso testado (#6).
		PartitionsRetentionDays: 90,
		QuotaSelectSkipPct:      100, // válido para a escolha pela folga (#41); isola o caso testado
		QuotaPollInterval:       5 * time.Minute,
		QuotaPollConcurrency:    4,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("config base deveria ser válida: %v", err)
	}

	// Tarefa ligada: concorrência inválida é erro.
	for _, v := range []int{0, -1} {
		bad := base
		bad.QuotaPollConcurrency = v
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_QUOTA_POLL_CONCURRENCY") {
			t.Errorf("ligada, QuotaPollConcurrency=%d: err = %v, want erro citando AIPP_QUOTA_POLL_CONCURRENCY", v, err)
		}
	}

	// Tarefa desligada (intervalo <= 0): o intervalo é aceito e a
	// concorrência não é validada.
	for _, interval := range []time.Duration{0, -time.Minute} {
		off := base
		off.QuotaPollInterval = interval
		if err := off.Validate(); err != nil {
			t.Errorf("QuotaPollInterval=%v deveria ser válido (desliga a tarefa): %v", interval, err)
		}
		for _, v := range []int{0, -1} {
			off.QuotaPollConcurrency = v
			if err := off.Validate(); err != nil {
				t.Errorf("desligada, QuotaPollConcurrency=%d não deveria ser validado: %v", v, err)
			}
		}
	}
}

// TestLoad_ConcurrencyCooldownDefaults valida o default do resfriamento por
// recusa de concorrência (RF-20, issue #66): 5s.
func TestLoad_ConcurrencyCooldownDefaults(t *testing.T) {
	// Valor vazio conta como "não definido" — isola o teste do ambiente.
	t.Setenv("AIPP_CONCURRENCY_COOLDOWN", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ConcurrencyCooldown != 5*time.Second {
		t.Errorf("ConcurrencyCooldown = %v, want 5s", cfg.ConcurrencyCooldown)
	}
}

// TestLoad_ConcurrencyCooldownOverrides valida a leitura de Go duration e o
// "0" que desliga o resfriamento (a não-penalização continua); negativo é
// rejeitado pelo Validate com o nome da variável.
func TestLoad_ConcurrencyCooldownOverrides(t *testing.T) {
	t.Setenv("AIPP_CONCURRENCY_COOLDOWN", "250ms")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load com 250ms: %v", err)
	}
	if cfg.ConcurrencyCooldown != 250*time.Millisecond {
		t.Errorf("ConcurrencyCooldown = %v, want 250ms", cfg.ConcurrencyCooldown)
	}

	t.Setenv("AIPP_CONCURRENCY_COOLDOWN", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load com 0: %v", err)
	}
	if cfg.ConcurrencyCooldown != 0 {
		t.Errorf("ConcurrencyCooldown = %v, want 0 (resfriamento desligado)", cfg.ConcurrencyCooldown)
	}

	t.Setenv("AIPP_CONCURRENCY_COOLDOWN", "-1s")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AIPP_CONCURRENCY_COOLDOWN") {
		t.Errorf("Load com -1s: err = %v, want erro citando AIPP_CONCURRENCY_COOLDOWN", err)
	}
}

// TestValidate_ConcurrencyCooldownNonNegative valida que o resfriamento
// aceita 0 (desliga) e qualquer valor positivo, mas nunca negativo — o
// zero value de Config (sem Load) também é válido.
func TestValidate_ConcurrencyCooldownNonNegative(t *testing.T) {
	base := Config{
		LogLevel:                        "info",
		LogFormat:                       "json",
		DevMode:                         true,
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		KeyWaitCap:                      5 * time.Minute, // teto da fila de espera (#67): zero value é inválido
		// Partitions: retenção válida para isolar o caso testado (#6).
		PartitionsRetentionDays: 90,
		QuotaSelectSkipPct:      100,
		QuotaPollConcurrency:    4,
	}
	for _, d := range []time.Duration{0, time.Second, 5 * time.Second, time.Minute} {
		ok := base
		ok.ConcurrencyCooldown = d
		if err := ok.Validate(); err != nil {
			t.Errorf("ConcurrencyCooldown=%v: err = %v, want nil", d, err)
		}
	}
	bad := base
	bad.ConcurrencyCooldown = -time.Second
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_CONCURRENCY_COOLDOWN") {
		t.Errorf("ConcurrencyCooldown<0: err = %v, want erro citando AIPP_CONCURRENCY_COOLDOWN", err)
	}
}

// TestLoad_KeyWaitDefaults valida os defaults da fila de espera por vaga
// (RF-21, issue #67): ligada e teto de 5 min por request.
func TestLoad_KeyWaitDefaults(t *testing.T) {
	t.Setenv("AIPP_KEY_WAIT_ENABLED", "")
	t.Setenv("AIPP_KEY_WAIT_CAP", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.KeyWaitEnabled {
		t.Error("KeyWaitEnabled = false, want true (fila ligada por padrão)")
	}
	if cfg.KeyWaitCap != 5*time.Minute {
		t.Errorf("KeyWaitCap = %v, want 5m", cfg.KeyWaitCap)
	}
}

// TestLoad_KeyWaitOverrides valida o interruptor booleano e o Go duration do
// teto; um teto inválido (0 ou negativo) é rejeitado pelo Validate com o nome
// da variável — inclusive com a fila desligada.
func TestLoad_KeyWaitOverrides(t *testing.T) {
	t.Setenv("AIPP_KEY_WAIT_ENABLED", "false")
	t.Setenv("AIPP_KEY_WAIT_CAP", "90s")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load com 90s: %v", err)
	}
	if cfg.KeyWaitEnabled {
		t.Error("KeyWaitEnabled = true, want false")
	}
	if cfg.KeyWaitCap != 90*time.Second {
		t.Errorf("KeyWaitCap = %v, want 90s", cfg.KeyWaitCap)
	}

	t.Setenv("AIPP_KEY_WAIT_CAP", "0")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AIPP_KEY_WAIT_CAP") {
		t.Errorf("Load com teto 0: err = %v, want erro citando AIPP_KEY_WAIT_CAP", err)
	}
	t.Setenv("AIPP_KEY_WAIT_CAP", "-5m")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AIPP_KEY_WAIT_CAP") {
		t.Errorf("Load com teto negativo: err = %v, want erro citando AIPP_KEY_WAIT_CAP", err)
	}
}

// TestValidate_KeyWaitCapPositive: o zero value de Config (sem Load) é
// inválido para o teto — diferente do resfriamento, que aceita 0.
func TestValidate_KeyWaitCapPositive(t *testing.T) {
	base := Config{
		LogLevel:                        "info",
		LogFormat:                       "json",
		DevMode:                         true,
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		QuotaSelectSkipPct:              100,
		QuotaPollConcurrency:            4,
		// Partitions: retenção válida para isolar o caso testado (#6).
		PartitionsRetentionDays: 90,
	}
	if err := base.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_KEY_WAIT_CAP") {
		t.Errorf("sem teto: err = %v, want erro citando AIPP_KEY_WAIT_CAP", err)
	}
	base.KeyWaitCap = time.Second
	if err := base.Validate(); err != nil {
		t.Errorf("com teto de 1s: err = %v, want nil", err)
	}
}

// TestValidate_PartitionsParams valida a config da manutenção de partições
// (issue #6): monthsAhead >= 0 e retenção >= 1 dia (retenção < 1 derrubaria
// partições do mês fechado imediatamente).
func TestValidate_PartitionsParams(t *testing.T) {
	base := Config{
		LogLevel:                        "info",
		LogFormat:                       "json",
		DevMode:                         true,
		UnderutilizationThresholdPct:    30,
		UnderutilizationDaysBeforeReset: 2,
		QuotaReadTimeout:                8 * time.Second,
		QuotaSnapshotTTL:                15 * time.Minute,
		KeyWaitCap:                      5 * time.Minute,
		QuotaSelectSkipPct:              100,
		QuotaPollConcurrency:            4,
		// Valores válidos para isolar o caso testado (mesmo padrão dos
		// demais TestValidate_*: zero value de Config é inválido aqui,
		// precedência KeyWaitCap).
		PartitionsMonthsAhead:   2,
		PartitionsRetentionDays: 90,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("config base deveria ser válida: %v", err)
	}

	negRetention := base
	negRetention.PartitionsRetentionDays = 0
	if err := negRetention.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_PARTITIONS_RETENTION_DAYS") {
		t.Errorf("PartitionsRetentionDays=0: err = %v, want erro citando AIPP_PARTITIONS_RETENTION_DAYS", err)
	}

	negMonths := base
	negMonths.PartitionsMonthsAhead = -1
	if err := negMonths.Validate(); err == nil || !strings.Contains(err.Error(), "AIPP_PARTITIONS_MONTHS_AHEAD") {
		t.Errorf("PartitionsMonthsAhead=-1: err = %v, want erro citando AIPP_PARTITIONS_MONTHS_AHEAD", err)
	}

	zeroMonths := base
	zeroMonths.PartitionsMonthsAhead = 0 // só o mês corrente: válido
	if err := zeroMonths.Validate(); err != nil {
		t.Errorf("PartitionsMonthsAhead=0: err = %v, want nil", err)
	}
}

// TestLoad_PartitionsDefaults valida os defaults 12-factor da manutenção de
// partições (issue #6): 2 meses à frente e retenção de 90 dias.
func TestLoad_PartitionsDefaults(t *testing.T) {
	t.Setenv("AIPP_PARTITIONS_MONTHS_AHEAD", "")
	t.Setenv("AIPP_PARTITIONS_RETENTION_DAYS", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PartitionsMonthsAhead != 2 {
		t.Errorf("PartitionsMonthsAhead default = %d, want 2", cfg.PartitionsMonthsAhead)
	}
	if cfg.PartitionsRetentionDays != 90 {
		t.Errorf("PartitionsRetentionDays default = %d, want 90", cfg.PartitionsRetentionDays)
	}
}

// TestLoad_PartitionsOverrides valida o override por env.
func TestLoad_PartitionsOverrides(t *testing.T) {
	t.Setenv("AIPP_PARTITIONS_MONTHS_AHEAD", "3")
	t.Setenv("AIPP_PARTITIONS_RETENTION_DAYS", "30")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PartitionsMonthsAhead != 3 {
		t.Errorf("PartitionsMonthsAhead = %d, want 3", cfg.PartitionsMonthsAhead)
	}
	if cfg.PartitionsRetentionDays != 30 {
		t.Errorf("PartitionsRetentionDays = %d, want 30", cfg.PartitionsRetentionDays)
	}
}
