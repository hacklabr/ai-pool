package config

import (
	"strings"
	"testing"
	"time"
)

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
