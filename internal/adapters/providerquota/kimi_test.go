package providerquota

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do leitor da Kimi (kimi.go). Fixtures adaptadas do kimi.test.js do
// openchamber mais o envelope de erro da sonda sem credencial (2026-12-11).
// =============================================================================

const (
	// kimiMigratedFixture foi capturado ao vivo em 2026-10-08 (kimi.test.js,
	// "ratio-based usages payload"): plano migrado. O limits[] repete a janela
	// de 5h de forma mais grosseira e limit_month_code é a parcela de código
	// do mensal — nenhum dos dois vira janela.
	kimiMigratedFixture = `{
		"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","used":"50","remaining":"50","resetTime":"2026-10-08T11:50:22.234058Z"}}],
		"usages":{
			"limit_5h":{"used_ratio":0.495422,"reset_time":"2026-10-08T11:50:22Z"},
			"limit_month_total":{"used_ratio":0.2636,"reset_time":"2026-10-18T00:00:00Z"},
			"limit_month_code":{"used_ratio":0.1907,"reset_time":"2026-10-18T00:00:00Z"}
		}}`

	// kimiLegacyFixture é o payload pré-migração (kimi.test.js): o bloco
	// semanal `usage` só traz `used`, nunca `remaining`.
	kimiLegacyFixture = `{
		"usage":{"limit":"100","used":"100","resetTime":"2026-08-04T06:21:48.514003Z"},
		"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","remaining":"100","resetTime":"2026-08-03T07:21:48.514003Z"}}]}`

	// kimiProbeAuthFixture é a resposta real da sonda sem credencial: HTTP 401.
	kimiProbeAuthFixture = `{"error":{"message":"Invalid Authentication","type":"invalid_authentication_error"}}`
)

func TestParseKimi_FormatoNovo(t *testing.T) {
	const (
		day   = 24 * time.Hour
		epoch = 1785659659 // segundos; × 1000 em milissegundos dá o mesmo instante
	)
	at := time.Unix(epoch, 0).UTC()
	cases := []struct {
		name  string
		body  string
		wants []wantWindow
	}{
		{"plano migrado (capturado em 2026-10-08)", kimiMigratedFixture, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(49.5422), reset: ts(time.Date(2026, 10, 8, 11, 50, 22, 0, time.UTC))},
			{kind: domain.QuotaWindowMonthly, label: "mensal", duration: 0, pct: f(26.36), reset: ts(time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC))},
		}},
		{"limit_7d é a janela semanal; reset null fica nil", `{"usages":{"limit_7d":{"used_ratio":0.25,"reset_time":null}}}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(25)},
		}},
		{"razão zero fica; entrada sem razão válida é pulada", `{"usages":{"limit_5h":{"used_ratio":0,"reset_time":null},"limit_month_total":{"used_ratio":"not-a-number","reset_time":null}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0)},
		}},
		{"razão como texto numérico; ordem fixa independe da ordem do JSON", `{"usages":{"limit_month_total":{"used_ratio":"0.2636"},"limit_7d":{"used_ratio":"0.25"},"limit_5h":{"used_ratio":"0.5"}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(50)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(25)},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(26.36)},
		}},
		{"fora de 0..1 satura", `{"usages":{"limit_5h":{"used_ratio":1.5},"limit_7d":{"used_ratio":-0.2}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(100)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(0)},
		}},
		{"reset_time: epoch segundos, milissegundos e texto numérico", `{"usages":{
			"limit_5h":{"used_ratio":0.1,"reset_time":1785659659},
			"limit_7d":{"used_ratio":0.2,"reset_time":1785659659000},
			"limit_month_total":{"used_ratio":0.3,"reset_time":"1785659659000"}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10), reset: ts(at)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(20), reset: ts(at)},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(30), reset: ts(at)},
		}},
		{"reset_time inválido, sem fuso ou zero → nil", `{"usages":{
			"limit_5h":{"used_ratio":0.1,"reset_time":"amanhã"},
			"limit_7d":{"used_ratio":0.2,"reset_time":"2026-10-08 11:50:22"},
			"limit_month_total":{"used_ratio":0.3,"reset_time":0}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(20)},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(30)},
		}},
		{"reset_time RFC3339 com fração", `{"usages":{"limit_5h":{"used_ratio":0.1,"reset_time":"2026-08-04T06:21:48.514003Z"}}}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10), reset: ts(time.Date(2026, 8, 4, 6, 21, 48, 514003000, time.UTC))},
		}},
		{"entradas que não são objeto são puladas; sem janela cai no formato antigo", `{"usages":{"limit_5h":null,"limit_7d":"x","limit_month_total":3},"usage":{"limit":"100","used":"25","resetTime":null},"limits":[]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(25)},
		}},
		{"usages sem razão válida cai no formato antigo", `{"usages":{"limit_month_code":{"used_ratio":0.19},"limit_5h":{"reset_time":null}},"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"40"}}]}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(40)},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseKimi(http.StatusOK, []byte(c.body))
			if err != nil {
				t.Fatalf("parseKimi: %v", err)
			}
			if snap.Source != "kimi" || snap.PlanLabel != "" {
				t.Errorf("Source/PlanLabel = %q/%q, want kimi/\"\"", snap.Source, snap.PlanLabel)
			}
			if snap.KeyID != 0 || snap.ProviderID != 0 || !snap.ReadAt.IsZero() {
				t.Errorf("o leitor não deveria carimbar KeyID/ProviderID/ReadAt: %+v", snap)
			}
			assertWindows(t, snap.Windows, c.wants)
		})
	}
}

func TestParseKimi_FormatoAntigo(t *testing.T) {
	const day = 24 * time.Hour
	at := time.Unix(1785659659, 0).UTC()
	cases := []struct {
		name  string
		body  string
		wants []wantWindow
	}{
		{"pré-migração (kimi.test.js)", kimiLegacyFixture, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(100), reset: ts(time.Date(2026, 8, 4, 6, 21, 48, 514003000, time.UTC))},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), reset: ts(time.Date(2026, 8, 3, 7, 21, 48, 514003000, time.UTC))},
		}},
		{"percentual pelo resto quando não há usado", `{"usage":{"limit":"2048","remaining":"512","resetTime":"2026-08-04T06:21:48.514003Z"},"limits":[]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(75), reset: ts(time.Date(2026, 8, 4, 6, 21, 48, 514003000, time.UTC))},
		}},
		{"usado prevalece sobre o resto", `{"usage":{"limit":"100","used":"30","remaining":"999","resetTime":null},"limits":[]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(30)},
		}},
		{"sem usado nem resto → sem percentual", `{"usage":{"limit":"100","resetTime":null},"limits":[]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal"},
		}},
		{"limits[] por unidade, rótulo e duração", `{"usage":null,"limits":[
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"10"}},
			{"window":{"duration":7,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"20"}},
			{"window":{"duration":30,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"30"}},
			{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","remaining":"100"}},
			{"window":{"duration":15,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":25,"resetTime":1785659659}},
			{"window":{"duration":2,"timeUnit":"TIME_UNIT_WEEK"},"detail":{"limit":"100","used":"40"}},
			{"window":{"duration":"abc","timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"50"}},
			{"window":{"duration":0,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"45"}},
			{"detail":{"limit":"100","used":"60"}},
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"}},
			{"window":null,"detail":{"limit":"100","remaining":"0"}},
			"x", null, 7, true, {}, [], {"window":"x","detail":"y"}
		]}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(20)},
			{kind: domain.QuotaWindowMonthly, label: "mensal", duration: 30 * day, pct: f(30)},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0)},
			{kind: domain.QuotaWindowOther, label: "15m", duration: 15 * time.Minute, pct: f(25), reset: ts(at)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(40)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(50)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(45)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(60)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(100)},
		}},
		{"saturação, limite inválido e detail vazio", `{"limits":[
			{"detail":{"limit":"100","used":"150"}},
			{"detail":{"limit":"100","remaining":"-5"}},
			{"detail":{"limit":"0","used":"10"}},
			{"detail":{"limit":"-1","used":"10"}},
			{"detail":{"limit":"abc","used":"10"}},
			{"detail":{"used":"10","remaining":"5"}},
			{"detail":{}}
		]}`, []wantWindow{
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(100)},
			{kind: domain.QuotaWindowOther, label: "cota", pct: f(100)},
			{kind: domain.QuotaWindowOther, label: "cota"},
			{kind: domain.QuotaWindowOther, label: "cota"},
			{kind: domain.QuotaWindowOther, label: "cota"},
			{kind: domain.QuotaWindowOther, label: "cota"},
			{kind: domain.QuotaWindowOther, label: "cota"},
		}},
		{"resetTime: epoch segundos, milissegundos, RFC3339 e inválido", `{"limits":[
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":1,"used":0,"resetTime":1785659659}},
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":1,"used":0,"resetTime":1785659659000}},
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":1,"used":0,"resetTime":"2026-10-08T11:50:22Z"}},
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":1,"used":0,"resetTime":"x"}},
			{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":1,"used":0}}
		]}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), reset: ts(at)},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), reset: ts(at)},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), reset: ts(time.Date(2026, 10, 8, 11, 50, 22, 0, time.UTC))},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0)},
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0)},
		}},
		{"usage e limits[] convivem, usage primeiro", `{"usage":{"limit":"100","used":"10"},"limits":[{"window":{"duration":7,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"20"}}]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(10)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(20)},
		}},
		{"usages que não é objeto → formato antigo", `{"usages":[],"usage":{"limit":"100","used":"70"},"limits":[]}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(70)},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseKimi(http.StatusOK, []byte(c.body))
			if err != nil {
				t.Fatalf("parseKimi: %v", err)
			}
			if snap.Source != "kimi" {
				t.Errorf("Source = %q, want kimi", snap.Source)
			}
			assertWindows(t, snap.Windows, c.wants)
		})
	}
}

func TestParseKimi_RespostaHibrida(t *testing.T) {
	migratedWithLegacyWeekly := strings.Replace(kimiMigratedFixture, `"limits":`,
		`"usage":{"limit":"100","used":"100","remaining":"0","resetTime":"2026-10-09T06:21:48.514003Z"},"limits":`, 1)
	cases := []struct {
		name  string
		body  string
		wants []wantWindow
	}{
		{"5h e mensal novos com usage semanal legado", migratedWithLegacyWeekly, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(49.5422), reset: ts(time.Date(2026, 10, 8, 11, 50, 22, 0, time.UTC))},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(26.36), reset: ts(time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC))},
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(100), reset: ts(time.Date(2026, 10, 9, 6, 21, 48, 514003000, time.UTC))},
		}},
		{"novo prevalece em duplicata e legado preenche semanal", `{
			"usage":{"limit":"100","used":"100","resetTime":"2026-12-24T06:21:48.514003Z"},
			"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"10"}}],
			"usages":{"limit_5h":{"used_ratio":0.75,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(75), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(100), reset: ts(time.Date(2026, 12, 24, 6, 21, 48, 514003000, time.UTC))},
		}},
		{"5h novo zero usa legado positivo com reset um segundo depois", `{
			"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"88","resetTime":"2026-12-23T12:00:01Z"}}],
			"usages":{"limit_5h":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(88), reset: ts(time.Date(2026, 12, 23, 12, 0, 1, 0, time.UTC))},
		}},
		{"semanal novo zero usa usage legado positivo com reset equivalente", `{
			"usage":{"limit":"100","used":"29","remaining":"85","resetTime":"2026-12-23T12:00:01Z"},
			"usages":{"limit_7d":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", pct: f(29), reset: ts(time.Date(2026, 12, 23, 12, 0, 1, 0, time.UTC))},
		}},
		{"reset divergente mantém zero novo", `{
			"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"88","resetTime":"2026-12-23T12:00:03Z"}}],
			"usages":{"limit_5h":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
		}},
		{"reset novo ausente mantém zero novo", `{
			"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":{"limit":"100","used":"88","resetTime":"2026-12-23T12:00:00Z"}}],
			"usages":{"limit_5h":{"used_ratio":0,"reset_time":null}}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0)},
		}},
		{"reset legado ausente mantém zero novo", `{
			"usage":{"limit":"100","used":"29","resetTime":null},
			"usages":{"limit_7d":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * 24 * time.Hour, pct: f(0), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
		}},
		{"plano novo não ganha semanal de placeholder legado zero", `{
			"usage":{"limit":"100","used":"0","remaining":"100","resetTime":"2026-12-23T12:00:00Z"},
			"usages":{
				"limit_5h":{"used_ratio":0.1,"reset_time":"2026-12-23T12:00:00Z"},
				"limit_month_total":{"used_ratio":0.2,"reset_time":"2027-01-01T00:00:00Z"}
			}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(20), reset: ts(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))},
		}},
		{"placeholder semanal zero não bloqueia legado semanal positivo posterior", `{
			"usage":{"limit":"100","used":"0","remaining":"100","resetTime":"2026-12-23T12:00:00Z"},
			"limits":[{"window":{"duration":7,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"35","resetTime":"2026-12-23T12:00:00Z"}}],
			"usages":{"limit_5h":{"used_ratio":0.1,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(10), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * 24 * time.Hour, pct: f(35), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
		}},
		{"semanal novo e legado zerados preserva janela nova válida", `{
			"usage":{"limit":"100","used":"0","remaining":"100","resetTime":"2026-12-23T12:00:00Z"},
			"usages":{"limit_7d":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * 24 * time.Hour, pct: f(0), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
		}},
		{"mensal novo zero nunca usa legado positivo", `{
			"limits":[{"window":{"duration":30,"timeUnit":"TIME_UNIT_DAY"},"detail":{"limit":"100","used":"88","resetTime":"2026-12-23T12:00:00Z"}}],
			"usages":{"limit_month_total":{"used_ratio":0,"reset_time":"2026-12-23T12:00:00Z"}}
		}`, []wantWindow{
			{kind: domain.QuotaWindowMonthly, label: "mensal", pct: f(0), reset: ts(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseKimi(http.StatusOK, []byte(c.body))
			if err != nil {
				t.Fatalf("parseKimi: %v", err)
			}
			assertWindows(t, snap.Windows, c.wants)
		})
	}
}

func TestParseKimi_StatusErro(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   domain.QuotaErrorKind
	}{
		{401, domain.QuotaErrAuthFailed},
		{403, domain.QuotaErrAuthFailed},
		{302, domain.QuotaErrProvider},
		{400, domain.QuotaErrProvider},
		{404, domain.QuotaErrProvider},
		{429, domain.QuotaErrProvider},
		{500, domain.QuotaErrProvider},
		{503, domain.QuotaErrProvider},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			snap, err := parseKimi(tc.status, []byte(` {"error":"nope"} `))
			assertQuotaError(t, snap, err, tc.kind, "kimi", tc.status, `{"error":"nope"}`)
		})
	}
	// A sonda sem credencial: HTTP 401 com o envelope real.
	snap, err := parseKimi(http.StatusUnauthorized, []byte(kimiProbeAuthFixture))
	assertQuotaError(t, snap, err, domain.QuotaErrAuthFailed, "kimi", 401, kimiProbeAuthFixture)

	// Status de erro nunca vira fotografia, mesmo com janelas no corpo.
	snap, err = parseKimi(http.StatusForbidden, []byte(`{"usages":{"limit_5h":{"used_ratio":0.5}}}`))
	assertQuotaError(t, snap, err, domain.QuotaErrAuthFailed, "kimi", 403, `{"usages":{"limit_5h":{"used_ratio":0.5}}}`)
}

func TestParseKimi_PayloadVazio(t *testing.T) {
	// HTTP 200 sem dado de uso algum — o que o endpoint real devolve para uma
	// chave sem plano de código (kimi-13 do ambiente de integração): o
	// provedor respondeu, mas não tinha janela. É o caso positivo no_plan, com
	// mensagem própria — não formato não reconhecido.
	for _, body := range []string{
		`{}`,
		`{"usage":null,"limits":[]}`,
		`{"limits":null,"usage":null}`,
		`{"usages":{},"usage":null,"limits":[]}`,
		`{"usages":[]}`,
		`{"usages":null,"limits":null}`,
		`{"usage":{},"limits":[],"usages":null,"extra":1}`,
		`{"usage":{"resetTime":null},"limits":[]}`,
	} {
		snap, err := parseKimi(http.StatusOK, []byte(body))
		assertQuotaError(t, snap, err, domain.QuotaErrNoPlan, "kimi", http.StatusOK, "resposta vazia do provedor (conta sem plano de código)")
	}
}

func TestParseKimi_ErroNoCorpo200(t *testing.T) {
	// Objeto de erro entregue dentro de um HTTP 200: credencial/permissão é
	// auth_failed; o resto é erro do provedor — sempre com a mensagem dele.
	cases := []struct {
		name string
		body string
		kind domain.QuotaErrorKind
		msg  string
	}{
		{"sonda sem credencial com status 200", `{"error":{"message":"Invalid Authentication","type":"invalid_authentication_error"}}`, domain.QuotaErrAuthFailed, "Invalid Authentication"},
		{"permissão pelo type", `{"error":{"message":"not allowed","type":"permission_error"}}`, domain.QuotaErrAuthFailed, "not allowed"},
		{"chave inválida pelo code", `{"error":{"message":"req failed","code":"invalid_api_key"}}`, domain.QuotaErrAuthFailed, "req failed"},
		{"token expirado", `{"error":{"message":"Token expired"}}`, domain.QuotaErrAuthFailed, "Token expired"},
		{"erro como texto", `{"error":"Unauthorized"}`, domain.QuotaErrAuthFailed, "Unauthorized"},
		{"cota do provedor", `{"error":{"message":"Insufficient quota","type":"insufficient_quota"}}`, domain.QuotaErrProvider, "Insufficient quota"},
		{"token como unidade não é credencial", `{"error":{"message":"token limit exceeded","type":"rate_limit"}}`, domain.QuotaErrProvider, "token limit exceeded"},
		{"sem message: o objeto é a mensagem", `{"error":{"type":"server_error","code":500}}`, domain.QuotaErrProvider, `{"code":500,"type":"server_error"}`},
		{"erro não é texto nem objeto", `{"error":42}`, domain.QuotaErrProvider, "erro da API de uso do provedor"},
		{"erro nulo não é erro", `{"error":null,"usage":{"limit":"1","used":"1"}}`, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseKimi(http.StatusOK, []byte(c.body))
			if c.kind == "" {
				if err != nil || snap == nil || len(snap.Windows) != 1 {
					t.Fatalf("erro nulo virou erro: (%+v, %v)", snap, err)
				}
				return
			}
			assertQuotaError(t, snap, err, c.kind, "kimi", http.StatusOK, c.msg)
		})
	}
}

// kimiRealHybridFixture reproduz a resposta real do endpoint para um plano
// com janelas de 5h e 7d (ambiente de integração, 2026-12-14; números
// alterados): o formato novo (`usages`, sem limit_month_total) vem JUNTO com
// o antigo (`usage` agora traz remaining; limits[] repete a 5h de forma
// grosseira). Só o `usages` vira janela.
const kimiRealHybridFixture = `{"usage":{"limit":"100","used":"10","remaining":"90","resetTime":"2026-12-14T12:34:56.123456Z"},` +
	`"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","used":"6","remaining":"94","resetTime":"2026-12-14T12:34:56.123456Z"}}],` +
	`"usages":{"limit_5h":{"used_ratio":0.0561,"reset_time":"2026-12-14T12:34:56Z"},"limit_7d":{"used_ratio":0.0952,"reset_time":"2026-12-21T12:34:56Z"}}}`

func TestParseKimi_RespostasReais(t *testing.T) {
	// Plano real (híbrido): as janelas vêm do usages, na ordem fixa.
	snap, err := parseKimi(http.StatusOK, []byte(kimiRealHybridFixture))
	if err != nil {
		t.Fatalf("parseKimi: %v", err)
	}
	assertWindows(t, snap.Windows, []wantWindow{
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(5.61), reset: ts(time.Date(2026, 12, 14, 12, 34, 56, 0, time.UTC))},
		{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * 24 * time.Hour, pct: f(9.52), reset: ts(time.Date(2026, 12, 21, 12, 34, 56, 0, time.UTC))},
	})

	// Chave sem plano de código: `{}` → no_plan com a mensagem nossa.
	snap, err = parseKimi(http.StatusOK, []byte(`{}`))
	assertQuotaError(t, snap, err, domain.QuotaErrNoPlan, "kimi", http.StatusOK, "resposta vazia do provedor (conta sem plano de código)")
}

func TestParseKimi_Malformed(t *testing.T) {
	cases := []struct{ name, body string }{
		{"corpo vazio", ""},
		{"só espaço", "   "},
		{"lixo", "not json"},
		{"null", "null"},
		{"lista", `[]`},
		{"texto", `"ok"`},
		{"usage não é objeto", `{"usage":"x","limits":[]}`},
		{"limits sem detail", `{"limits":[{}, null, "x", 7, {"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"}}]}`},
		{"detail não é objeto", `{"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},"detail":"100"}]}`},
		{"usages com conteúdo desconhecido", `{"usages":{"limit_month_code":{"used_ratio":0.19}}}`},
		{"usages com razão inválida e sem formato antigo", `{"usages":{"limit_5h":{"used_ratio":"abc"}},"limits":[]}`},
		{"campo desconhecido com valor não é payload vazio", `{"usage":{"limite":"100","usado":"1"},"limits":[]}`},
		{"lixo após o objeto", `{"usage":{"limit":"1","used":"0"}} x`},
		{"dois objetos", `{"usage":{"limit":"1","used":"0"}}{}`},
		{"json quebrado", `{"usage":{"limit":"1","used":"0"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseKimi(http.StatusOK, []byte(c.body))
			assertQuotaError(t, snap, err, domain.QuotaErrMalformed, "kimi", http.StatusOK, "resposta da API de uso sem janela de cota legível")
		})
	}
}
