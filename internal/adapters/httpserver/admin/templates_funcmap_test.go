package admin

import (
	"math"
	"testing"
)

// funcInt64String resolve um helper do funcmap com a assinatura esperada
// (falha o teste se o helper não estiver registrado com func(int64) string).
func funcInt64String(t *testing.T, name string) func(int64) string {
	t.Helper()
	fn, ok := templateFuncMap()[name].(func(int64) string)
	if !ok {
		t.Fatalf("helper %q ausente do funcmap ou com assinatura inesperada", name)
	}
	return fn
}

// TestFmtMTokens valida o formatador de tokens em milhões (issue #44):
// 0 → "0"; abaixo de 10M com UMA casa decimal e vírgula; a partir de 10M
// inteiro com separador pt-BR; arredondamento meio para longe do zero;
// prefixo "-" defensivo para negativos; sem overflow nas bordas MinInt64 /
// MaxInt64 (aritmética só int64, arredondamento por quociente/resto).
func TestFmtMTokens(t *testing.T) {
	f := funcInt64String(t, "fmtMTokens")
	tests := []struct {
		in   int64
		want string
	}{
		// Casos da especificação.
		{0, "0"},
		{500_000, "0,5"},
		{5_200_000, "5,2"},
		{9_999_999, "10"},
		{10_000_000, "10"},
		{74_261_798, "74"},
		{1_627_943_371, "1.628"},
		{4_555_200_681, "4.555"},
		// Faixa < 10M: sempre UMA casa decimal; meio para cima no décimo de
		// milhão. Valores > 0 abaixo de 50.000 exibem "0,0" (não "0" — só o
		// zero real exibe "0").
		{1, "0,0"},
		{49_999, "0,0"},
		{50_000, "0,1"},
		{149_999, "0,1"},
		{150_000, "0,2"},
		{1_234_567, "1,2"},
		{9_949_999, "9,9"},
		{9_950_000, "10"}, // 9,95 → 10,0 → inteiro
		// Faixa ≥ 10M: meio para cima no milhão.
		{10_499_999, "10"},
		{10_500_000, "11"},
		{999_999_999, "1.000"},
		// Negativos (defensivo) e bordas do int64. MinInt64 é fixado em
		// MaxInt64 pela negação — mesma saída após o arredondamento; MaxInt64
		// exercita o arredondamento por quociente/resto no topo do tipo
		// (somar 500.000 antes de dividir transbordaria).
		{-500_000, "-0,5"},
		{-74_261_798, "-74"},
		{-1_627_943_371, "-1.628"},
		{math.MinInt64, "-9.223.372.036.855"},
		{math.MaxInt64, "9.223.372.036.855"},
	}
	for _, tc := range tests {
		if got := f(tc.in); got != tc.want {
			t.Errorf("fmtMTokens(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestFmtNumber Grupo de milhar pt-BR do fmtNumber (corpo movido para
// groupThousands): trava a saída histórica que os templates já consomem.
func TestFmtNumber(t *testing.T) {
	f := funcInt64String(t, "fmtNumber")
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{7, "7"},
		{999, "999"},
		{1_000, "1.000"},
		{74_261_798, "74.261.798"},
		{4_555_200_681, "4.555.200.681"},
		{-1_628, "-1.628"},
	}
	for _, tc := range tests {
		if got := f(tc.in); got != tc.want {
			t.Errorf("fmtNumber(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
