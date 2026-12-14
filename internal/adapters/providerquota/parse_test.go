package providerquota

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Helpers compartilhados pelos testes dos interpretadores + testes dos
// helpers de decodificação (parse.go).
// =============================================================================

// f é o atalho para ponteiro de float nas tabelas de espera.
func f(v float64) *float64 { return &v }

// ts é o atalho para ponteiro de tempo nas tabelas de espera.
func ts(t time.Time) *time.Time { return &t }

// wantWindow descreve uma janela esperada; campo ponteiro nil = ausente.
type wantWindow struct {
	kind      domain.QuotaWindowKind
	label     string
	duration  time.Duration
	pct       *float64
	reset     *time.Time
	unit      string
	used      *float64
	total     *float64
	remaining *float64
}

// assertWindows compara as janelas na ordem. Percentual com tolerância de
// 1e-9: razão × 100 e usado/limite trazem ruído de ponto flutuante.
func assertWindows(t *testing.T, got []domain.QuotaWindow, want []wantWindow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("janelas = %d, want %d:\n%+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.kind || g.Label != w.label || g.Duration != w.duration || g.Unit != w.unit {
			t.Errorf("janela[%d] = {%s %q %v %q}, want {%s %q %v %q}",
				i, g.Kind, g.Label, g.Duration, g.Unit, w.kind, w.label, w.duration, w.unit)
		}
		if !eqFloat(g.UsedPct, w.pct) {
			t.Errorf("janela[%d].UsedPct = %s, want %s", i, fmtFloat(g.UsedPct), fmtFloat(w.pct))
		}
		if !eqTime(g.ResetAt, w.reset) {
			t.Errorf("janela[%d].ResetAt = %v, want %v", i, g.ResetAt, w.reset)
		}
		if !eqFloat(g.Used, w.used) || !eqFloat(g.Total, w.total) || !eqFloat(g.Remaining, w.remaining) {
			t.Errorf("janela[%d] valores = %s/%s/%s, want %s/%s/%s", i,
				fmtFloat(g.Used), fmtFloat(g.Total), fmtFloat(g.Remaining),
				fmtFloat(w.used), fmtFloat(w.total), fmtFloat(w.remaining))
		}
	}
}

// eqFloat compara dois ponteiros de float (nil ≠ 0) com tolerância 1e-9.
func eqFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return math.Abs(*a-*b) <= 1e-9
}

// eqTime compara dois ponteiros de tempo (nil ≠ zero).
func eqTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// fmtFloat escreve um ponteiro de float para mensagens de erro.
func fmtFloat(v *float64) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%.6g", *v)
}

// assertQuotaError verifica um erro classificado de um leitor: sem fotografia,
// *domain.QuotaError com tipo, origem, status e mensagem esperados.
func assertQuotaError(t *testing.T, snap *domain.QuotaSnapshot, err error, kind domain.QuotaErrorKind, source string, status int, msg string) {
	t.Helper()
	if snap != nil {
		t.Fatalf("falha virou fotografia: %+v", snap)
	}
	var qe *domain.QuotaError
	if !errors.As(err, &qe) {
		t.Fatalf("err = %v (%T), want *domain.QuotaError", err, err)
	}
	if qe.Kind != kind || qe.Source != source || qe.Status != status || qe.Msg != msg {
		t.Errorf("erro = {%s %q %d %q}, want {%s %q %d %q}", qe.Kind, qe.Source, qe.Status, qe.Msg, kind, source, status, msg)
	}
}

// =============================================================================
// parse.go
// =============================================================================

func TestDecodeObject(t *testing.T) {
	cases := map[string]bool{
		`{}`:                             true,
		`{"a":1}`:                        true,
		`  {"a":{"b":[1,{"c":null}]}}  `: true,
		``:                               false,
		`   `:                            false,
		`null`:                           false,
		`[]`:                             false,
		`[{}]`:                           false,
		`"x"`:                            false,
		`123`:                            false,
		`{`:                              false,
		`{"a":1} x`:                      false, // lixo após o objeto
		`{"a":1}{}`:                      false, // dois valores
		`{"a":1,}`:                       false,
	}
	for body, want := range cases {
		if _, ok := decodeObject([]byte(body)); ok != want {
			t.Errorf("decodeObject(%q) ok = %v, want %v", body, ok, want)
		}
	}

	obj, ok := decodeObject([]byte(`{"n":1785659659993,"s":"1","b":true}`))
	if !ok {
		t.Fatal("objeto válido rejeitado")
	}
	if _, isNum := obj["n"].(json.Number); !isNum {
		t.Errorf("número deveria virar json.Number, veio %T", obj["n"])
	}
	if _, isStr := obj["s"].(string); !isStr {
		t.Errorf("texto deveria continuar string, veio %T", obj["s"])
	}
	if _, isBool := obj["b"].(bool); !isBool {
		t.Errorf("booleano deveria continuar bool, veio %T", obj["b"])
	}
}

func TestAsNumber(t *testing.T) {
	root, ok := decodeObject([]byte(`{"i":42,"f":0.5,"neg":-3,"big":1785659659993,` +
		`"s":"100","sp":" 7 ","e":"1e3","empty":"","blank":"  ","abc":"abc","nan":"NaN","inf":"Inf",` +
		`"b":true,"nul":null,"obj":{},"arr":[]}`))
	if !ok {
		t.Fatal("fixture inválida")
	}
	cases := []struct {
		key  string
		want float64
		ok   bool
	}{
		{"i", 42, true},
		{"f", 0.5, true},
		{"neg", -3, true},
		{"big", 1785659659993, true},
		{"s", 100, true},
		{"sp", 7, true},
		{"e", 1000, true},
		{"empty", 0, false},
		{"blank", 0, false},
		{"abc", 0, false},
		{"nan", 0, false},
		{"inf", 0, false},
		{"b", 0, false},
		{"nul", 0, false},
		{"obj", 0, false},
		{"arr", 0, false},
	}
	for _, c := range cases {
		got, ok := asNumber(root[c.key])
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("asNumber(%s) = (%v, %v), want (%v, %v)", c.key, got, ok, c.want, c.ok)
		}
	}
	if got, ok := asNumber(root["missing"]); ok {
		t.Errorf("campo ausente virou número %v", got)
	}
	if p := asNumberPtr(root["i"]); p == nil || *p != 42 {
		t.Errorf("asNumberPtr = %v, want 42", p)
	}
	if p := asNumberPtr(root["abc"]); p != nil {
		t.Errorf("asNumberPtr de texto inválido = %v, want nil", p)
	}
}

func TestAsString(t *testing.T) {
	for in, want := range map[string]string{"a": "a", "  b  ": "b", "": "", "   ": ""} {
		got, ok := asString(in)
		if ok != (want != "") || got != want {
			t.Errorf("asString(%q) = (%q, %v), want (%q, %v)", in, got, ok, want, want != "")
		}
	}
	for _, in := range []any{nil, 42, true, json.Number("1"), []any{}} {
		if got, ok := asString(in); ok {
			t.Errorf("asString(%v) = (%q, true), want ausente", in, got)
		}
	}
}

func TestParseTimestamp(t *testing.T) {
	// 1785659659 s == 1785659659000 ms: as quatro grafias dão o mesmo instante.
	const sec, ms = 1785659659, 1785659659000
	same := time.Unix(sec, 0).UTC()
	cases := []struct {
		name string
		json string
		want time.Time
		ok   bool
	}{
		{"epoch milissegundos (número)", `1785659659000`, same, true},
		{"epoch segundos (número)", `1785659659`, same, true},
		{"epoch milissegundos (texto numérico)", `"1785659659000"`, same, true},
		{"epoch segundos (texto numérico)", `"1785659659"`, same, true},
		{"limite da faixa: 1e12 é milissegundos", `1000000000000`, time.Unix(1_000_000_000, 0).UTC(), true},
		{"RFC3339 Z", `"2026-10-08T11:50:22Z"`, time.Date(2026, 10, 8, 11, 50, 22, 0, time.UTC), true},
		{"RFC3339 com fração", `"2026-08-04T06:21:48.514003Z"`, time.Date(2026, 8, 4, 6, 21, 48, 514003000, time.UTC), true},
		{"RFC3339 com fuso", `"2026-10-08T11:50:22+08:00"`, time.Date(2026, 10, 8, 3, 50, 22, 0, time.UTC), true},
		{"ano 2100 em milissegundos", `4102444800000`, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), true},
		{"null", `null`, time.Time{}, false},
		{"texto vazio", `""`, time.Time{}, false},
		{"só espaço", `"  "`, time.Time{}, false},
		{"texto não é data", `"amanhã"`, time.Time{}, false},
		{"data sem fuso (espaço)", `"2026-10-08 11:50:22"`, time.Time{}, false},
		{"data sem fuso (ISO)", `"2026-10-08T11:50:22"`, time.Time{}, false},
		{"zero (número)", `0`, time.Time{}, false},
		{"zero (texto)", `"0"`, time.Time{}, false},
		{"negativo", `-5`, time.Time{}, false},
		{"booleano", `true`, time.Time{}, false},
		{"objeto", `{}`, time.Time{}, false},
		{"lista", `[]`, time.Time{}, false},
		{"ano 10000 (acima do máximo)", `253402300800000`, time.Time{}, false},
		{"absurdo", `1e300`, time.Time{}, false},
		{"infinito", `"1e400"`, time.Time{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, ok := decodeObject([]byte(`{"t":` + c.json + `}`))
			if !ok {
				t.Fatalf("fixture inválida: %s", c.json)
			}
			got, ok := parseTimestamp(root["t"])
			if ok != c.ok {
				t.Fatalf("parseTimestamp(%s) ok = %v, want %v (got %v)", c.json, ok, c.ok, got)
			}
			if ok && !got.Equal(c.want) {
				t.Errorf("parseTimestamp(%s) = %v, want %v", c.json, got, c.want)
			}
		})
	}
	if _, ok := parseTimestamp(nil); ok {
		t.Error("nil deveria ser ausente")
	}
}

func TestEpochToTime_FracaoDeSegundo(t *testing.T) {
	// Milissegundos com fração preservada; segundos com fração viram ms.
	got, ok := epochToTime(1785659659993)
	if !ok || got.Nanosecond() != 993000000 {
		t.Errorf("epochToTime(ms) = (%v, %v), want fração 993ms", got, ok)
	}
	got, ok = epochToTime(1785659659.5)
	if !ok || got.Nanosecond() != 500000000 {
		t.Errorf("epochToTime(s fracionário) = (%v, %v), want fração 500ms", got, ok)
	}
}

func TestPct(t *testing.T) {
	for in, want := range map[float64]float64{-5: 0, 0: 0, 50.5: 50.5, 100: 100, 150: 100} {
		if got := pct(in); *got != want {
			t.Errorf("pct(%v) = %v, want %v", in, *got, want)
		}
	}
	for in, want := range map[string]*float64{`"42"`: f(42), `"42.5"`: f(42.5), `120`: f(100), `-3`: f(0), `null`: nil, `"abc"`: nil, `true`: nil} {
		root, _ := decodeObject([]byte(`{"v":` + in + `}`))
		if got := pctOf(root["v"]); !eqFloat(got, want) {
			t.Errorf("pctOf(%s) = %s, want %s", in, fmtFloat(got), fmtFloat(want))
		}
	}
}

func TestSecondsToDuration(t *testing.T) {
	cases := map[float64]time.Duration{
		0:            0,
		-1:           0,
		3600:         time.Hour,
		18000:        5 * time.Hour,
		604800:       7 * 24 * time.Hour,
		9000:         150 * time.Minute,
		9e9:          9e9 * time.Second,
		1e10:         0, // acima do que int64 de nanossegundos representa
		1e300:        0,
		math.NaN():   0,
		math.Inf(1):  0,
		math.Inf(-1): 0,
	}
	for in, want := range cases {
		if got := secondsToDuration(in); got != want {
			t.Errorf("secondsToDuration(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestWindowKind(t *testing.T) {
	cases := []struct {
		d     time.Duration
		kind  domain.QuotaWindowKind
		label string
	}{
		{5 * time.Hour, domain.QuotaWindow5h, "5h"},
		{300 * time.Minute, domain.QuotaWindow5h, "5h"},
		{7 * 24 * time.Hour, domain.QuotaWindowWeekly, "semanal"},
		{28 * 24 * time.Hour, domain.QuotaWindowMonthly, "mensal"},
		{30 * 24 * time.Hour, domain.QuotaWindowMonthly, "mensal"},
		{31 * 24 * time.Hour, domain.QuotaWindowMonthly, "mensal"},
		{0, domain.QuotaWindowOther, "cota"},
		{-time.Hour, domain.QuotaWindowOther, "cota"},
		{time.Hour, domain.QuotaWindowOther, "1h"},
		{150 * time.Minute, domain.QuotaWindowOther, "150m"},
		{90 * time.Second, domain.QuotaWindowOther, "90s"},
		{6 * 24 * time.Hour, domain.QuotaWindowOther, "6d"},
		{14 * 24 * time.Hour, domain.QuotaWindowOther, "14d"},
		{27 * 24 * time.Hour, domain.QuotaWindowOther, "27d"},
		{32 * 24 * time.Hour, domain.QuotaWindowOther, "32d"},
	}
	for _, c := range cases {
		kind, label := windowKind(c.d)
		if kind != c.kind || label != c.label {
			t.Errorf("windowKind(%v) = (%s, %q), want (%s, %q)", c.d, kind, label, c.kind, c.label)
		}
	}
}

func TestMalformed(t *testing.T) {
	err := malformed("zai", 200)
	if err.Kind != domain.QuotaErrMalformed || err.Source != "zai" || err.Status != 200 || err.Msg == "" {
		t.Errorf("malformed = %+v", err)
	}
}
