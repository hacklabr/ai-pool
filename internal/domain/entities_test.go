package domain

import (
	"testing"
	"time"
)

// =============================================================================
// Elegibilidade de uma chave para seleção (IsUsable) — RF-22, #68.
// A chave desativada manualmente nunca é elegível, mesmo com uma data de
// retorno no passado: só o admin a devolve. A auto-desativada segue a reativação
// lazy (data passada → elegível; futura ou ausente → não).
// =============================================================================

func TestProviderKey_IsUsable(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	cases := []struct {
		name   string
		status KeyStatus
		until  *time.Time
		want   bool
	}{
		{"enabled é elegível", KeyStatusEnabled, nil, true},
		{"auto_disabled com data passada (reativação lazy)", KeyStatusAutoDisabled, &past, true},
		{"auto_disabled com data futura", KeyStatusAutoDisabled, &future, false},
		{"auto_disabled sem data (no_plan)", KeyStatusAutoDisabled, nil, false},
		{"manual_disabled sem data", KeyStatusManualDisabled, nil, false},
		{"manual_disabled com data passada nunca volta sozinha", KeyStatusManualDisabled, &past, false},
		{"manual_disabled com data futura", KeyStatusManualDisabled, &future, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := &ProviderKey{Status: c.status, DisabledUntil: c.until}
			if got := k.IsUsable(now); got != c.want {
				t.Errorf("IsUsable(%s, until=%v) = %v, want %v", c.status, c.until, got, c.want)
			}
		})
	}
}
