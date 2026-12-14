package providerquota

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do leitor da Z.ai (zai.go). Fixtures adaptadas dos testes do
// openchamber (zai.test.js e zhipuai-coding-plan.test.js) mais o envelope de
// erro da sonda sem credencial (2026-12-11).
// =============================================================================

const (
	// zaiTokensFixture: janelas de 5h, semanal e MCP em TOKENS_LIMIT
	// (zai.test.js — "surfaces 5-hour, weekly, and MCP quota windows").
	zaiTokensFixture = `{"data":{"limits":[
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":0},
		{"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":100,"nextResetTime":1785659659993},
		{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":0,"nextResetTime":1787128459979}
	]}}`

	// zaiCreditsFixture: CREDIT_LIMIT com valores e plano (zai.test.js —
	// "maps CREDIT_LIMIT entries to windows with credit value labels and plan
	// level").
	zaiCreditsFixture = `{"code":200,"data":{"limits":[
		{"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":12000,"currentValue":65,"remaining":11934,"percentage":1,"nextResetTime":1787257978907},
		{"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":60000,"currentValue":65,"remaining":59934,"percentage":1,"nextResetTime":1787844668997}
	],"level":"pro"}}`

	// zaiLiteFixture: CREDIT_LIMIT + TIME_LIMIT com success:true explícito
	// (zhipuai-coding-plan.test.js).
	zaiLiteFixture = `{"code":200,"success":true,"data":{"limits":[
		{"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":2000,"currentValue":900,"remaining":1100,"percentage":45,"nextResetTime":1797930060000},
		{"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":10000,"currentValue":6000,"remaining":4000,"percentage":60,"nextResetTime":1798425600000},
		{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":5,"nextResetTime":1798425600000}
	],"level":"lite"}}`

	// zaiProbeAuthFixture é a resposta real da sonda sem credencial:
	// HTTP 200 com a recusa de autenticação dentro do envelope.
	zaiProbeAuthFixture = `{"code":1001,"msg":"Authentication parameter not received in Header, unable to authenticate","success":false}`

	oneWindow = `{"data":{"limits":[{"type":"TIME_LIMIT","percentage":5}]}}`
)

func TestParseZai_Janelas(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name  string
		body  string
		plan  string
		wants []wantWindow
	}{
		{"5h, semanal e MCP em TOKENS_LIMIT", zaiTokensFixture, "", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), unit: "tokens"},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(100), reset: ts(time.UnixMilli(1785659659993).UTC()), unit: "tokens"},
			{kind: domain.QuotaWindowMonthly, label: "MCP Tools", duration: 30 * day, pct: f(0), reset: ts(time.UnixMilli(1787128459979).UTC())},
		}},
		{"CREDIT_LIMIT com valores e plano pro", zaiCreditsFixture, "pro", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(1), reset: ts(time.UnixMilli(1787257978907).UTC()), unit: "credits", used: f(65), total: f(12000), remaining: f(11934)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(1), reset: ts(time.UnixMilli(1787844668997).UTC()), unit: "credits", used: f(65), total: f(60000), remaining: f(59934)},
		}},
		{"plano lite com success:true", zaiLiteFixture, "lite", []wantWindow{
			{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(45), reset: ts(time.UnixMilli(1797930060000).UTC()), unit: "credits", used: f(900), total: f(2000), remaining: f(1100)},
			{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(60), reset: ts(time.UnixMilli(1798425600000).UTC()), unit: "credits", used: f(6000), total: f(10000), remaining: f(4000)},
			{kind: domain.QuotaWindowMonthly, label: "MCP Tools", duration: 30 * day, pct: f(5), reset: ts(time.UnixMilli(1798425600000).UTC())},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseZai(http.StatusOK, []byte(c.body))
			if err != nil {
				t.Fatalf("parseZai: %v", err)
			}
			if snap.Source != "zai" || snap.PlanLabel != c.plan {
				t.Errorf("Source/PlanLabel = %q/%q, want zai/%q", snap.Source, snap.PlanLabel, c.plan)
			}
			if snap.KeyID != 0 || snap.ProviderID != 0 || !snap.ReadAt.IsZero() {
				t.Errorf("o leitor não deveria carimbar KeyID/ProviderID/ReadAt: %+v", snap)
			}
			assertWindows(t, snap.Windows, c.wants)
		})
	}
}

func TestParseZai_DuracaoKindRotulo(t *testing.T) {
	// unit × number → duração → kind e rótulo; entradas inúteis são puladas.
	const day = 24 * time.Hour
	body := `{"data":{"limits":[
		{"type":"TOKENS_LIMIT","unit":3,"number":1,"percentage":10},
		{"type":"TOKENS_LIMIT","unit":6,"number":2,"percentage":20},
		{"type":"TOKENS_LIMIT","unit":6,"number":4,"percentage":30},
		{"type":"TOKENS_LIMIT","unit":3,"number":744,"percentage":40},
		{"type":"TOKENS_LIMIT","unit":5,"number":1,"percentage":50},
		{"type":"TOKENS_LIMIT","unit":3,"percentage":60},
		{"type":"TOKENS_LIMIT","unit":3,"number":0,"percentage":70},
		{"type":"TOKENS_LIMIT","unit":3,"number":-5,"percentage":71},
		{"type":"TOKENS_LIMIT","unit":"3","number":"2.5","percentage":80},
		{"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":90,"nextResetTime":1785659659},
		{"type":"OUTRO_LIMIT","unit":3,"number":5,"percentage":99},
		{"type":"tokens_limit","unit":3,"number":5,"percentage":99},
		{"type":"","unit":3,"number":5,"percentage":99},
		{"type":null,"unit":3,"number":5,"percentage":99},
		{"unit":3,"number":5,"percentage":99},
		null, "TIME_LIMIT", 7, true, [],
		{"type":"TOKENS_LIMIT","unit":"x","number":5,"percentage":1},
		{"type":"TOKENS_LIMIT","unit":1e300,"number":5,"percentage":1},
		{"type":"TOKENS_LIMIT","unit":3,"number":1e300,"percentage":1}
	]}}`
	want := []wantWindow{
		{kind: domain.QuotaWindowOther, label: "1h", duration: time.Hour, pct: f(10), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "14d", duration: 14 * day, pct: f(20), unit: "tokens"},
		{kind: domain.QuotaWindowMonthly, label: "mensal", duration: 28 * day, pct: f(30), unit: "tokens"},
		{kind: domain.QuotaWindowMonthly, label: "mensal", duration: 31 * day, pct: f(40), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(50), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(60), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(70), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(71), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "150m", duration: 150 * time.Minute, pct: f(80), unit: "tokens"},
		{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(90), reset: ts(time.Unix(1785659659, 0).UTC()), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(1), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(1), unit: "tokens"},
		{kind: domain.QuotaWindowOther, label: "cota", pct: f(1), unit: "tokens"},
	}
	snap, err := parseZai(http.StatusOK, []byte(body))
	if err != nil {
		t.Fatalf("parseZai: %v", err)
	}
	assertWindows(t, snap.Windows, want)
}

func TestParseZai_PercentualERenovacao(t *testing.T) {
	// percent: número ou texto numérico; inválido → nil; fora da faixa satura.
	// nextResetTime: epoch em segundos e em milissegundos dão o mesmo
	// instante; zero, nulo ou inválido → nil; RFC3339 também é aceito.
	const day = 24 * time.Hour
	at := time.Unix(1785659659, 0).UTC()
	body := `{"data":{"limits":[
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":"42.5","nextResetTime":1785659659},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":"abc","nextResetTime":"amanhã"},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":150,"nextResetTime":0},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":-5,"nextResetTime":"0"},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":true,"nextResetTime":null},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":null,"nextResetTime":"1785659659000"},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":"","nextResetTime":1785659659000},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":"2026-10-08T11:50:22+08:00"},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":253402300800000},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":true},
		{"type":"TIME_LIMIT","percentage":100,"nextResetTime":1785659659}
	]}}`
	want := []wantWindow{
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(42.5), reset: ts(at), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(100), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(0), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, reset: ts(at), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, reset: ts(at), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(12), reset: ts(time.Date(2026, 10, 8, 3, 50, 22, 0, time.UTC)), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(12), unit: "tokens"},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(12), unit: "tokens"},
		{kind: domain.QuotaWindowMonthly, label: "MCP Tools", duration: 30 * day, pct: f(100), reset: ts(at)},
	}
	snap, err := parseZai(http.StatusOK, []byte(body))
	if err != nil {
		t.Fatalf("parseZai: %v", err)
	}
	assertWindows(t, snap.Windows, want)
}

func TestParseZai_Valores(t *testing.T) {
	// currentValue/usage/remaining: cada um só quando numérico. Unit vem do
	// tipo; TIME_LIMIT não tem unidade.
	const day = 24 * time.Hour
	body := `{"data":{"limits":[
		{"type":"CREDIT_LIMIT","unit":3,"number":5,"currentValue":"65.5","usage":12000,"remaining":"x"},
		{"type":"CREDIT_LIMIT","unit":6,"number":1,"currentValue":true,"usage":null,"remaining":-1},
		{"type":"TOKENS_LIMIT","unit":3,"number":5,"currentValue":1,"usage":2,"remaining":3},
		{"type":"TIME_LIMIT","unit":5,"number":1,"currentValue":4,"usage":5,"remaining":6}
	]}}`
	want := []wantWindow{
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, unit: "credits", used: f(65.5), total: f(12000)},
		{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, unit: "credits", remaining: f(-1)},
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, unit: "tokens", used: f(1), total: f(2), remaining: f(3)},
		{kind: domain.QuotaWindowMonthly, label: "MCP Tools", duration: 30 * day, used: f(4), total: f(5), remaining: f(6)},
	}
	snap, err := parseZai(http.StatusOK, []byte(body))
	if err != nil {
		t.Fatalf("parseZai: %v", err)
	}
	assertWindows(t, snap.Windows, want)
}

func TestParseZai_Plano(t *testing.T) {
	// data.level só vale como texto não vazio; qualquer outra coisa é ignorada.
	cases := map[string]string{
		`{"level":"pro","limits":[{"type":"TIME_LIMIT"}]}`:     "pro",
		`{"level":"  Lite ","limits":[{"type":"TIME_LIMIT"}]}`: "Lite",
		`{"level":"","limits":[{"type":"TIME_LIMIT"}]}`:        "",
		`{"level":"   ","limits":[{"type":"TIME_LIMIT"}]}`:     "",
		`{"level":3,"limits":[{"type":"TIME_LIMIT"}]}`:         "",
		`{"level":null,"limits":[{"type":"TIME_LIMIT"}]}`:      "",
		`{"level":true,"limits":[{"type":"TIME_LIMIT"}]}`:      "",
	}
	for data, want := range cases {
		snap, err := parseZai(http.StatusOK, []byte(`{"data":`+data+`}`))
		if err != nil {
			t.Fatalf("parseZai(%s): %v", data, err)
		}
		if snap.PlanLabel != want {
			t.Errorf("PlanLabel de %s = %q, want %q", data, snap.PlanLabel, want)
		}
	}
}

func TestParseZai_StatusErro(t *testing.T) {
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
			snap, err := parseZai(tc.status, []byte(` {"error":"nope"} `))
			assertQuotaError(t, snap, err, tc.kind, "zai", tc.status, `{"error":"nope"}`)
		})
	}
	// Status de erro com envelope de falha no corpo continua sendo erro de
	// status: o corpo só abastece a mensagem.
	_, err := parseZai(401, []byte(zaiProbeAuthFixture))
	assertQuotaError(t, nil, err, domain.QuotaErrAuthFailed, "zai", 401,
		`{"code":1001,"msg":"Authentication parameter not received in Header, unable to authenticate","success":false}`)
}

func TestParseZai_FalhaNoEnvelope(t *testing.T) {
	// Falha de negócio dentro de um HTTP 200: auth_failed para os códigos de
	// credencial, provider_error para os demais; msg sanitizada e curta.
	cases := []struct {
		name string
		body string
		kind domain.QuotaErrorKind
		msg  string
	}{
		{"sonda sem credencial (code 1001)", zaiProbeAuthFixture, domain.QuotaErrAuthFailed,
			"Authentication parameter not received in Header, unable to authenticate"},
		{"token expirado (zai.test.js)", `{"code":1001,"msg":"Token expired","success":false}`, domain.QuotaErrAuthFailed, "Token expired"},
		{"code 1002", `{"code":1002,"msg":"invalid","success":false}`, domain.QuotaErrAuthFailed, "invalid"},
		{"code 1003", `{"code":1003,"msg":"invalid","success":false}`, domain.QuotaErrAuthFailed, "invalid"},
		{"code 1004", `{"code":1004,"msg":"invalid","success":false}`, domain.QuotaErrAuthFailed, "invalid"},
		{"code como texto", `{"code":"1002","msg":"expired","success":false}`, domain.QuotaErrAuthFailed, "expired"},
		{"code 401 no corpo: token expirado (referência Zhipu)", `{"code":401,"msg":"令牌已过期或验证不正确","success":false}`, domain.QuotaErrAuthFailed, "令牌已过期或验证不正确"},
		{"sem plano de código (resposta real, code 500)", zaiRealNoPlanFixture, domain.QuotaErrNoPlan, "conta sem plano de código no provedor"},
		{"sem plano de código: msg em inglês, sem diferenciar maiúsculas", `{"code":500,"msg":"No Coding Plan found for this account","success":false}`, domain.QuotaErrNoPlan, "conta sem plano de código no provedor"},
		{"sem plano de código prevalece sobre o código de auth", `{"code":1001,"msg":"当前用户不存在coding plan","success":false}`, domain.QuotaErrNoPlan, "conta sem plano de código no provedor"},
		{"sem plano de código declarado só pelo código", `{"code":500,"msg":"当前用户不存在coding plan"}`, domain.QuotaErrNoPlan, "conta sem plano de código no provedor"},
		{"coding sem plan não é o caso sem plano", `{"code":500,"msg":"coding quota exceeded","success":false}`, domain.QuotaErrProvider, "coding quota exceeded"},
		{"code 403 no corpo", `{"code":403,"msg":"forbidden","success":false}`, domain.QuotaErrAuthFailed, "forbidden"},
		{"código desconhecido", `{"code":500,"msg":"internal error","success":false}`, domain.QuotaErrProvider, "internal error"},
		{"code 200 com success:false", `{"code":200,"msg":"odd","success":false}`, domain.QuotaErrProvider, "odd"},
		{"código desconhecido sem msg", `{"code":500,"success":false}`, domain.QuotaErrProvider, "erro da API de uso do provedor (código 500)"},
		{"1001 sem msg", `{"code":1001,"success":false}`, domain.QuotaErrAuthFailed, "erro da API de uso do provedor (código 1001)"},
		{"sem code nem msg", `{"success":false}`, domain.QuotaErrProvider, "erro da API de uso do provedor"},
		{"code ≠ 200 sem success (regra da referência)", `{"code":500,"msg":"db down","data":null}`, domain.QuotaErrProvider, "db down"},
		{"code 1001 sem success", `{"code":1001,"msg":"no header"}`, domain.QuotaErrAuthFailed, "no header"},
		{"msg não é texto", `{"code":500,"msg":42,"success":false}`, domain.QuotaErrProvider, "erro da API de uso do provedor (código 500)"},
		{"msg vazia", `{"code":500,"msg":"   ","success":false}`, domain.QuotaErrProvider, "erro da API de uso do provedor (código 500)"},
		{"msg com quebras de linha", "{\"code\":500,\"msg\":\"linha 1\\n\\tlinha 2\",\"success\":false}", domain.QuotaErrProvider, "linha 1 linha 2"},
		{"msg longa é truncada", `{"code":500,"msg":"` + strings.Repeat("x", 300) + `","success":false}`, domain.QuotaErrProvider, strings.Repeat("x", 200) + "..."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseZai(http.StatusOK, []byte(c.body))
			assertQuotaError(t, snap, err, c.kind, "zai", http.StatusOK, c.msg)
		})
	}
	// A falha no envelope vem antes da leitura das janelas: um corpo com
	// success:false e limits válidos é erro, não fotografia.
	_, err := parseZai(http.StatusOK, []byte(`{"code":1001,"success":false,"data":{"limits":[{"type":"TIME_LIMIT"}]}}`))
	assertQuotaError(t, nil, err, domain.QuotaErrAuthFailed, "zai", http.StatusOK, "erro da API de uso do provedor (código 1001)")
}

func TestParseZai_EnvelopeSemFalha(t *testing.T) {
	// Corpos 200 que NÃO declaram falha seguem para a leitura das janelas.
	for _, body := range []string{
		`{"data":{"limits":[{"type":"TIME_LIMIT","percentage":1}]}}`,            // sem code nem success
		`{"code":200,"data":{"limits":[{"type":"TIME_LIMIT","percentage":2}]}}`, // code de sucesso
		`{"code":200,"success":true,"msg":"ok","data":{"limits":[{"type":"TIME_LIMIT","percentage":3}]}}`,
		`{"code":0,"success":true,"data":{"limits":[{"type":"TIME_LIMIT","percentage":4}]}}`, // success explícito prevalece sobre o code
		`{"code":"200","data":{"limits":[{"type":"TIME_LIMIT","percentage":5}]}}`,            // code como texto
	} {
		snap, err := parseZai(http.StatusOK, []byte(body))
		if err != nil {
			t.Errorf("parseZai(%s): %v", body, err)
			continue
		}
		if len(snap.Windows) != 1 {
			t.Errorf("parseZai(%s): %d janelas, want 1", body, len(snap.Windows))
		}
	}
}

// zaiRealWorkingFixture reproduz a resposta real de um plano "max" (ambiente
// de integração, 2026-12-14; números alterados): envelope completo (code 200,
// success:true, msg), só CREDIT_LIMIT (5h e semanal), sem TIME_LIMIT;
// nextResetTime em milissegundos; percentage inteiro.
const zaiRealWorkingFixture = `{"code":200,"msg":"Operation successful","data":{"limits":[` +
	`{"type":"CREDIT_LIMIT","unit":3,"number":5,"usage":25000,"currentValue":9500,"remaining":15500,"percentage":38,"nextResetTime":1797260724485},` +
	`{"type":"CREDIT_LIMIT","unit":6,"number":1,"usage":130000,"currentValue":9100,"remaining":120900,"percentage":7,"nextResetTime":1797827738997}],` +
	`"level":"max"},"success":true}`

// zaiRealNoPlanFixture é a resposta real das chaves sem plano de código (ids
// 4, 5 e 15 do ambiente de integração): HTTP 200 com code 500 e
// "当前用户不存在coding plan" (o usuário não tem coding plan). A chave é
// válida — não é auth_failed —, mas não há cota para ler: é o caso positivo
// no_plan, com texto nosso em PT-BR (zaiMsgNoCodingPlan).
const zaiRealNoPlanFixture = `{"code":500,"msg":"当前用户不存在coding plan","success":false}`

// TestParseZai_RespostasReais: as duas formas reais do endpoint (estrutura
// real, números alterados).
func TestParseZai_RespostasReais(t *testing.T) {
	const day = 24 * time.Hour

	snap, err := parseZai(http.StatusOK, []byte(zaiRealWorkingFixture))
	if err != nil {
		t.Fatalf("plano max: %v", err)
	}
	if snap.Source != "zai" || snap.PlanLabel != "max" {
		t.Errorf("Source/PlanLabel = %q/%q, want zai/max", snap.Source, snap.PlanLabel)
	}
	assertWindows(t, snap.Windows, []wantWindow{
		{kind: domain.QuotaWindow5h, label: "5h", duration: 5 * time.Hour, pct: f(38), reset: ts(time.UnixMilli(1797260724485).UTC()), unit: "credits", used: f(9500), total: f(25000), remaining: f(15500)},
		{kind: domain.QuotaWindowWeekly, label: "semanal", duration: 7 * day, pct: f(7), reset: ts(time.UnixMilli(1797827738997).UTC()), unit: "credits", used: f(9100), total: f(130000), remaining: f(120900)},
	})

	// Sem plano de código: no_plan com a mensagem nossa — a chave autentica,
	// a conta não tem plano. É a classe que autoriza tirar a chave do pool.
	snap, err = parseZai(http.StatusOK, []byte(zaiRealNoPlanFixture))
	assertQuotaError(t, snap, err, domain.QuotaErrNoPlan, "zai", http.StatusOK, "conta sem plano de código no provedor")
}

func TestParseZai_Malformed(t *testing.T) {
	cases := []struct{ name, body string }{
		{"corpo vazio", ""},
		{"só espaço", "   "},
		{"lixo", "not json"},
		{"null", "null"},
		{"lista", `[]`},
		{"lista com o objeto dentro", `[{"data":{"limits":[{"type":"TIME_LIMIT"}]}}]`},
		{"texto", `"ok"`},
		{"objeto vazio", `{}`},
		{"sem data", `{"code":200,"success":true,"msg":"ok"}`},
		{"data null", `{"data":null}`},
		{"data lista", `{"data":[]}`},
		{"data texto", `{"data":"x"}`},
		{"sem limits", `{"data":{"level":"pro"}}`},
		{"limits vazio", `{"data":{"limits":[]}}`},
		{"limits null", `{"data":{"limits":null}}`},
		{"limits objeto", `{"data":{"limits":{"type":"TIME_LIMIT"}}}`},
		{"limits texto", `{"data":{"limits":"TIME_LIMIT"}}`},
		{"só tipos desconhecidos", `{"data":{"limits":[{"type":"FOO"},{"type":""},{"type":null},{},{"type":7}]}}`},
		{"entradas que não são objeto", `{"data":{"limits":[null,"TIME_LIMIT",7,true,[]]}}`},
		{"lixo após o objeto", `{"data":{"limits":[{"type":"TIME_LIMIT"}]}} x`},
		{"dois objetos", oneWindow + `{}`},
		{"json quebrado", `{"data":{"limits":[{"type":"TIME_LIMIT"}]`},
		{"envelope de sucesso sem limits", `{"code":200,"success":true,"data":{"level":"pro"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap, err := parseZai(http.StatusOK, []byte(c.body))
			assertQuotaError(t, snap, err, domain.QuotaErrMalformed, "zai", http.StatusOK, "resposta da API de uso sem janela de cota legível")
		})
	}
}
