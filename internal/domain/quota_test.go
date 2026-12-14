package domain

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// =============================================================================
// Testes dos helpers PUROS da cota real (RF-14).
// =============================================================================

func fp(v float64) *float64 { return &v }
func ts(h, m int) time.Time { return time.Date(2026, 12, 14, h, m, 0, 0, time.UTC) }

// TestQuotaSnapshot_IsFresh valida o reaproveitamento por idade máxima.
func TestQuotaSnapshot_IsFresh(t *testing.T) {
	readAt := ts(10, 0)
	now := ts(10, 10)
	cases := []struct {
		name   string
		snap   QuotaSnapshot
		maxAge time.Duration
		want   bool
	}{
		{"sem ReadAt nunca é fresca", QuotaSnapshot{}, 15 * time.Minute, false},
		{"lida agora", QuotaSnapshot{ReadAt: now}, 15 * time.Minute, true},
		{"dentro do prazo", QuotaSnapshot{ReadAt: readAt}, 15 * time.Minute, true},
		{"exatamente no prazo", QuotaSnapshot{ReadAt: readAt}, 10 * time.Minute, true},
		{"fora do prazo", QuotaSnapshot{ReadAt: readAt}, 9 * time.Minute, false},
		{"ReadAt no futuro (relógio adiantado)", QuotaSnapshot{ReadAt: now.Add(time.Minute)}, time.Minute, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.snap.IsFresh(now, c.maxAge); got != c.want {
				t.Errorf("IsFresh = %v, want %v", got, c.want)
			}
		})
	}
}

// TestQuotaSnapshot_Percentuais valida MaxUsedPct/HeadroomPct/OverThresholdWindows.
func TestQuotaSnapshot_Percentuais(t *testing.T) {
	snap := QuotaSnapshot{Windows: []QuotaWindow{
		{Kind: QuotaWindow5h, UsedPct: fp(42.5)},
		{Kind: QuotaWindowWeekly, UsedPct: fp(87)},
		{Kind: QuotaWindowMonthly, UsedPct: fp(13.2)},
		{Kind: QuotaWindowOther, Label: "MCP Tools"}, // sem percentual
	}}

	max := snap.MaxUsedPct()
	if max == nil || *max != 87 {
		t.Fatalf("MaxUsedPct = %v, want 87", max)
	}
	head := snap.HeadroomPct()
	if head == nil || *head != 13 {
		t.Fatalf("HeadroomPct = %v, want 13", head)
	}

	// O ponteiro devolvido é cópia: mutar não altera a fotografia.
	*max = 0
	if again := snap.MaxUsedPct(); again == nil || *again != 87 {
		t.Fatalf("MaxUsedPct após mutar a cópia = %v, want 87", again)
	}

	over := snap.OverThresholdWindows(50)
	if len(over) != 1 || over[0].Kind != QuotaWindowWeekly {
		t.Errorf("OverThresholdWindows(50) = %+v, want só weekly", over)
	}
	if over := snap.OverThresholdWindows(100); len(over) != 0 {
		t.Errorf("OverThresholdWindows(100) = %+v, want vazio", over)
	}
	if over := snap.OverThresholdWindows(13.2); len(over) != 3 {
		t.Errorf("OverThresholdWindows(13.2) = %d janelas, want 3 (>= é inclusivo)", len(over))
	}
}

// TestQuotaSnapshot_SemPercentual: sem nenhuma janela com percentual, os
// helpers devolvem nil — nunca 0%.
func TestQuotaSnapshot_SemPercentual(t *testing.T) {
	snap := QuotaSnapshot{Windows: []QuotaWindow{{Kind: QuotaWindow5h, Used: fp(10), Total: fp(100)}}}
	if got := snap.MaxUsedPct(); got != nil {
		t.Errorf("MaxUsedPct = %v, want nil", got)
	}
	if got := snap.HeadroomPct(); got != nil {
		t.Errorf("HeadroomPct = %v, want nil", got)
	}
	if got := snap.OverThresholdWindows(0); len(got) != 0 {
		t.Errorf("OverThresholdWindows(0) = %+v, want vazio", got)
	}
	if _, ok := snap.BlockedReset(ts(10, 0)); ok {
		t.Error("BlockedReset sem percentual deve devolver ok=false")
	}
}

// TestQuotaSnapshot_BlockedReset valida a renovação mais tardia entre as
// janelas esgotadas com renovação futura.
func TestQuotaSnapshot_BlockedReset(t *testing.T) {
	now := ts(10, 0)
	t1 := now.Add(2 * time.Hour)
	t2 := now.Add(3 * time.Hour)
	past := now.Add(-time.Hour)

	cases := []struct {
		name      string
		windows   []QuotaWindow
		wantAt    *time.Time
		wantFound bool
	}{
		{
			name: "nenhuma esgotada",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, UsedPct: fp(99), ResetAt: &t1},
			},
		},
		{
			name: "uma esgotada",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, UsedPct: fp(100), ResetAt: &t1},
				{Kind: QuotaWindowWeekly, UsedPct: fp(40), ResetAt: &t2},
			},
			wantAt: &t1, wantFound: true,
		},
		{
			name: "duas esgotadas vale a mais tardia",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, UsedPct: fp(100), ResetAt: &t1},
				{Kind: QuotaWindowWeekly, UsedPct: fp(105.5), ResetAt: &t2},
			},
			wantAt: &t2, wantFound: true,
		},
		{
			name: "esgotada com renovação no passado é ignorada",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, UsedPct: fp(100), ResetAt: &past},
				{Kind: QuotaWindowWeekly, UsedPct: fp(100), ResetAt: &t1},
			},
			wantAt: &t1, wantFound: true,
		},
		{
			name: "esgotada sem renovação informada é ignorada",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, UsedPct: fp(100)},
			},
		},
		{
			name: "esgotada sem percentual é ignorada",
			windows: []QuotaWindow{
				{Kind: QuotaWindow5h, ResetAt: &t1},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := (QuotaSnapshot{Windows: c.windows}).BlockedReset(now)
			if ok != c.wantFound {
				t.Fatalf("BlockedReset ok = %v, want %v", ok, c.wantFound)
			}
			if !ok {
				return
			}
			if !got.Equal(*c.wantAt) {
				t.Errorf("BlockedReset = %v, want %v", got, c.wantAt)
			}
		})
	}
}

// TestQuotaError_FormatEKinds valida Error() e QuotaErrorKindOf.
func TestQuotaError_FormatEKinds(t *testing.T) {
	cases := []struct {
		err  *QuotaError
		want string
	}{
		{&QuotaError{Kind: QuotaErrNotSupported}, "quota read: not_supported"},
		{&QuotaError{Kind: QuotaErrAuthFailed, Source: "kimi", Status: 401, Msg: "Invalid Authentication"}, "quota read: auth_failed (kimi) HTTP 401: Invalid Authentication"},
		{&QuotaError{Kind: QuotaErrNetwork, Msg: "usage request failed"}, "quota read: network_error: usage request failed"},
	}
	for _, c := range cases {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}

	wrapped := fmt.Errorf("layer: %w", &QuotaError{Kind: QuotaErrMalformed})
	kind, ok := QuotaErrorKindOf(wrapped)
	if !ok || kind != QuotaErrMalformed {
		t.Errorf("QuotaErrorKindOf(envolvido) = (%q, %v), want (malformed_response, true)", kind, ok)
	}
	if kind, ok := QuotaErrorKindOf(errors.New("qualquer coisa")); ok {
		t.Errorf("QuotaErrorKindOf(erro comum) = (%q, true), want ok=false", kind)
	}
	if kind, ok := QuotaErrorKindOf(nil); ok {
		t.Errorf("QuotaErrorKindOf(nil) = (%q, true), want ok=false", kind)
	}
}
