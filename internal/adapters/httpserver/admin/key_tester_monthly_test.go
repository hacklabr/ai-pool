package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// =============================================================================
// Cota mensal da assinatura (#72) no teste de chaves: 429 "monthly usage
// limit" com data de renovação do plano → quota_monthly + próxima renovação,
// evento com disabled_until_source plan_renewal e sem correção pela leitura;
// sem a data → a decisão de antes (quota_exceeded, Retry-After/1h) e a dica
// marcadora que liga o aviso do cartão.
// =============================================================================

// kimiMonthly429Body é o texto real da recusa de cota mensal do Kimi (#72):
// sem Retry-After e sem data no corpo.
const kimiMonthly429Body = `{"error":{"message":"You've reached your monthly usage limit for this billing cycle. Your quota will reset in the next cycle."}}`

// requireNextRenewal afirma que until é a próxima ocorrência do dia da âncora
// à meia-noite UTC, estritamente futura e a no máximo um mês à frente.
func requireNextRenewal(t *testing.T, until *time.Time, renewal time.Time) {
	t.Helper()
	if until == nil {
		t.Fatal("disabled_until = nil, want a próxima renovação do plano")
	}
	if got := time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, time.UTC); !until.Equal(got) || until.Location() != time.UTC {
		t.Errorf("disabled_until = %v (%s), want meia-noite UTC", until, until.Location())
	}
	if until.Day() != renewal.Day() {
		t.Errorf("disabled_until dia %d, want o dia da âncora %d", until.Day(), renewal.Day())
	}
	if !until.After(time.Now()) {
		t.Errorf("disabled_until %v não é futura", until)
	}
	if until.Sub(time.Now()) > 32*24*time.Hour {
		t.Errorf("disabled_until %v além de um mês, want a próxima ocorrência", until)
	}
}

// TestDecideTestAction_MonthlyQuota_AnchoredToPlanRenewal: com a data de
// renovação do plano, o 429 mensal vira quota_monthly com disabled_until =
// próxima renovação (não o Retry-After nem o fallback de 1h) — para os dois
// slugs do Kimi e mesmo com Retry-After no header.
func TestDecideTestAction_MonthlyQuota_AnchoredToPlanRenewal(t *testing.T) {
	renewal := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	headers := []struct {
		name   string
		header http.Header
	}{
		{"sem Retry-After", http.Header{}},
		{"com Retry-After (ignorado: não diz respeito ao ciclo mensal)", http.Header{"Retry-After": []string{"60"}}},
	}
	for _, slug := range []string{"kimi", "moonshot"} {
		for _, h := range headers {
			t.Run(slug+"/"+h.name, func(t *testing.T) {
				newStatus, reason, until, persist := decideTestAction(slug, http.StatusTooManyRequests, h.header, []byte(kimiMonthly429Body), &renewal)
				if !persist || newStatus != string(domain.KeyStatusAutoDisabled) {
					t.Fatalf("persist/newStatus = %v/%q, want true/auto_disabled", persist, newStatus)
				}
				if reason != domain.ReasonQuotaMonthly {
					t.Errorf("reason = %q, want %q", reason, domain.ReasonQuotaMonthly)
				}
				requireNextRenewal(t, until, renewal)
			})
		}
	}
}

// TestDecideTestAction_MonthlyQuota_NoRenewalDate_KeepsProvisional: sem a
// data de renovação, o 429 mensal segue como antes — quota_exceeded com
// Retry-After ou o fallback de 1h.
func TestDecideTestAction_MonthlyQuota_NoRenewalDate_KeepsProvisional(t *testing.T) {
	t.Run("fallback 1h", func(t *testing.T) {
		before := time.Now()
		newStatus, reason, until, persist := decideTestAction("kimi", http.StatusTooManyRequests, http.Header{}, []byte(kimiMonthly429Body), nil)
		if !persist || newStatus != string(domain.KeyStatusAutoDisabled) || reason != domain.ReasonQuotaExceeded {
			t.Fatalf("persist/newStatus/reason = %v/%q/%q, want true/auto_disabled/quota_exceeded", persist, newStatus, reason)
		}
		if until == nil {
			t.Fatal("disabled_until = nil, want o fallback de 1h")
		}
		if d := until.Sub(before); d < 50*time.Minute || d > 70*time.Minute {
			t.Errorf("disabled_until delta = %v, want ~1h", d)
		}
	})
	t.Run("Retry-After do header", func(t *testing.T) {
		_, reason, until, _ := decideTestAction("kimi", http.StatusTooManyRequests, http.Header{"Retry-After": []string{"120"}}, []byte(kimiMonthly429Body), nil)
		if reason != domain.ReasonQuotaExceeded {
			t.Errorf("reason = %q, want quota_exceeded", reason)
		}
		if d := time.Until(*until); d < 110*time.Second || d > 130*time.Second {
			t.Errorf("disabled_until delta = %v, want ~2min (Retry-After)", d)
		}
	})
}

// TestDecideTestAction_PlanRenewalOnlyAnchorsMonthly: a data de renovação só
// ancora o 429 MENSAL — as demais janelas (semanal, 5h, período) continuam
// quota_exceeded com Retry-After/1h, e a recusa de concorrência segue sem
// persistir mesmo com a data cadastrada.
func TestDecideTestAction_PlanRenewalOnlyAnchorsMonthly(t *testing.T) {
	renewal := time.Now().AddDate(0, 0, 5)
	cases := []struct {
		name        string
		statusCode  int
		body        string
		wantReason  domain.KeyDisabledReason
		wantPersist bool
	}{
		{"semanal (texto real)", 429, `{"error":{"message":"You've reached your weekly (7-day) usage limit. Your quota will reset when the current 7-day window ends."}}`, domain.ReasonQuotaExceeded, true},
		{"5h (texto real)", 429, `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}}`, domain.ReasonQuotaExceeded, true},
		{"período", 429, `You've reached your usage limit for this period.`, domain.ReasonQuotaExceeded, true},
		{"concorrência", 429, `{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again."}}`, "", false},
		{"403 com texto mensal é auth", 403, kimiMonthly429Body, domain.ReasonAuthFailed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, reason, _, persist := decideTestAction("kimi", tc.statusCode, http.Header{}, []byte(tc.body), &renewal)
			if reason != tc.wantReason || persist != tc.wantPersist {
				t.Errorf("reason/persist = %q/%v, want %q/%v", reason, persist, tc.wantReason, tc.wantPersist)
			}
		})
	}
}

// TestMonthlyNoRenewal: a dica marcadora liga só no 429 mensal sem a data —
// com a data (motivo quota_monthly), noutras camadas, na auth ou sem ação
// persistida, nada muda.
func TestMonthlyNoRenewal(t *testing.T) {
	renewal := time.Now().AddDate(0, 0, 5)
	cases := []struct {
		name     string
		reason   domain.KeyDisabledReason
		layer    string
		renewal  *time.Time
		wantHint bool
	}{
		{"429 mensal sem data", domain.ReasonQuotaExceeded, routing.LimitLayerMonthly, nil, true},
		{"429 mensal com data (quota_monthly)", domain.ReasonQuotaMonthly, routing.LimitLayerMonthly, &renewal, false},
		{"quota_exceeded com data (não ocorre; guardado)", domain.ReasonQuotaExceeded, routing.LimitLayerMonthly, &renewal, false},
		{"429 de 5h sem data", domain.ReasonQuotaExceeded, routing.LimitLayerWindow5h, nil, false},
		{"429 semanal sem data", domain.ReasonQuotaExceeded, routing.LimitLayerWeekly, nil, false},
		{"auth com texto mensal", domain.ReasonAuthFailed, routing.LimitLayerMonthly, nil, false},
		{"não persistido", "", routing.LimitLayerMonthly, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := monthlyNoRenewal(tc.reason, tc.layer, tc.renewal); got != tc.wantHint {
				t.Errorf("monthlyNoRenewal = %v, want %v", got, tc.wantHint)
			}
		})
	}
}

// TestTestDisableAuditExtra: só o mensal ancorado leva motivo, data e a fonte
// plan_renewal no evento; os demais casos mantêm o payload de sempre.
func TestTestDisableAuditExtra(t *testing.T) {
	until := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	extra := testDisableAuditExtra(domain.ReasonQuotaMonthly, &until)
	if extra == nil {
		t.Fatal("extra = nil, want motivo/data/fonte do mensal ancorado")
	}
	for k, want := range map[string]any{
		"reason":                string(domain.ReasonQuotaMonthly),
		"disabled_until":        until.Format(time.RFC3339),
		"disabled_until_source": "plan_renewal",
	} {
		if extra[k] != want {
			t.Errorf("extra[%q] = %v, want %v", k, extra[k], want)
		}
	}
	if disabledUntilSourcePlanRenewal != "plan_renewal" {
		t.Errorf("constante da fonte = %q, want plan_renewal (vocabulário do routing)", disabledUntilSourcePlanRenewal)
	}
	for _, tc := range []struct {
		name   string
		reason domain.KeyDisabledReason
		until  *time.Time
	}{
		{"quota_exceeded", domain.ReasonQuotaExceeded, &until},
		{"auth_failed", domain.ReasonAuthFailed, nil},
		{"quota_monthly sem data (não ocorre)", domain.ReasonQuotaMonthly, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := testDisableAuditExtra(tc.reason, tc.until); got != nil {
				t.Errorf("extra = %v, want nil", got)
			}
		})
	}
}

// TestKeyTester_MonthlyAnchored_SkipsQuotaUnlock: o mensal ancorado não vai
// para o corretor pela leitura (a leitura não vê a cota mensal) — nem pelo
// engate, nem pelo próprio corretor.
func TestKeyTester_MonthlyAnchored_SkipsQuotaUnlock(t *testing.T) {
	a := NewApp(nil, &mockSessionStore{}, nil, true, "")
	fake := &fakeQuotaUnlockScheduler{}
	a.SetQuotaUnlockCorrector(fake)
	kt := &keyTesterImpl{app: a}

	until := time.Now().Add(5 * 24 * time.Hour)
	kt.scheduleQuotaUnlock(context.Background(), testOrg, testKey, domain.ReasonQuotaMonthly, &until, routing.LimitLayerMonthly)
	if len(fake.all()) != 0 {
		t.Errorf("agendamentos = %d, want 0 para quota_monthly", len(fake.all()))
	}
}

// TestFormatDisabledMessage_Monthly: o 429 mensal tem cabeçalho próprio e
// segue mostrando a data de reativação e o motivo.
func TestFormatDisabledMessage_Monthly(t *testing.T) {
	until := time.Now().Add(5 * 24 * time.Hour)
	msg := formatDisabledMessage(http.StatusTooManyRequests, domain.ReasonQuotaMonthly, &until, 100*time.Millisecond)
	for _, want := range []string{"Cota mensal da assinatura esgotada (429)", "reativação em " + until.Format("02/01 15:04"), "[quota_monthly]"} {
		if !strings.Contains(msg, want) {
			t.Errorf("mensagem = %q, want trecho %q", msg, want)
		}
	}
	if strings.Contains(msg, "Sem cota / rate limit") {
		t.Errorf("mensagem = %q, não deveria usar o cabeçalho genérico do 429", msg)
	}
	// Os demais 429 continuam com o cabeçalho de antes.
	if msg := formatDisabledMessage(http.StatusTooManyRequests, domain.ReasonQuotaExceeded, &until, 0); !strings.Contains(msg, "Sem cota / rate limit (429)") {
		t.Errorf("mensagem quota_exceeded = %q, want o cabeçalho genérico", msg)
	}
}
