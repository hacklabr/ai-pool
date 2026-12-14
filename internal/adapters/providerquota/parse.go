// =============================================================================
// Decodificação compartilhada pelos interpretadores (zai.go, kimi.go).
//
// As APIs de uso não são documentadas e o tipo dos campos varia entre planos
// (número vira texto numérico; a renovação vem como epoch em segundos, em
// milissegundos ou como RFC3339). Os interpretadores leem o corpo como valores
// JSON genéricos (json.Number preserva a precisão) e passam por estes helpers.
//
// Regra: o que não decodifica é AUSENTE (nil, ou duração 0), nunca um valor
// inventado — UsedPct nil ≠ 0%. Sem dependências externas.
// =============================================================================

package providerquota

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

const (
	// epochMillisCutoff separa epoch em segundos (< 1e12) de epoch em
	// milissegundos (≥ 1e12): 1e12 s seria o ano 33658; 1e12 ms é 2001-09-09.
	epochMillisCutoff = 1e12
	// epochMaxMillis é o ano 10000 em milissegundos. Acima disso o valor é
	// lixo (estouraria o int64 na conversão) e vira data ausente.
	epochMaxMillis = 253402300800000
)

// decodeObject decodifica o corpo como um único objeto JSON. ok=false para
// corpo vazio, inválido, com lixo após o objeto ou que não seja um objeto.
// Números viram json.Number (sem perda de precisão).
func decodeObject(body []byte) (map[string]any, bool) {
	// json.Valid percorre o corpo inteiro: o Decoder sozinho aceitaria lixo
	// depois do objeto.
	if !json.Valid(body) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, false
	}
	obj, ok := root.(map[string]any)
	return obj, ok
}

// asObject devolve v como objeto JSON.
func asObject(v any) (map[string]any, bool) {
	obj, ok := v.(map[string]any)
	return obj, ok
}

// asArray devolve v como lista JSON.
func asArray(v any) ([]any, bool) {
	arr, ok := v.([]any)
	return arr, ok
}

// asNumber aceita número JSON ou texto numérico finito (com trim). Qualquer
// outro valor — bool, null, objeto, "", "abc", "NaN", "Inf" — é ausente.
func asNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// asNumberPtr é asNumber em forma de ponteiro (nil quando ausente).
func asNumberPtr(v any) *float64 {
	f, ok := asNumber(v)
	if !ok {
		return nil
	}
	return &f
}

// asString aceita texto não vazio (com trim).
func asString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = strings.TrimSpace(s)
	return s, s != ""
}

// parseTimestamp converte a renovação de uma janela em instante: epoch
// (número ou texto numérico — < 1e12 em segundos, ≥ 1e12 em milissegundos) ou
// texto RFC3339. Zero, negativo, ausente ou inválido → ok=false (o chamador
// deixa ResetAt nil). Texto sem fuso não é interpretado: sem fuso não há
// instante — não se inventa um.
func parseTimestamp(v any) (time.Time, bool) {
	switch x := v.(type) {
	case json.Number:
		f, ok := asNumber(x)
		if !ok {
			return time.Time{}, false
		}
		return epochToTime(f)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}, false
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC(), true
		}
		f, ok := asNumber(s)
		if !ok {
			return time.Time{}, false
		}
		return epochToTime(f)
	}
	return time.Time{}, false
}

// epochToTime converte epoch (segundos ou milissegundos, ver
// epochMillisCutoff) em instante UTC. Valor não positivo, não finito ou acima
// de epochMaxMillis → ok=false.
func epochToTime(epoch float64) (time.Time, bool) {
	if epoch <= 0 || math.IsInf(epoch, 0) || math.IsNaN(epoch) {
		return time.Time{}, false
	}
	ms := epoch
	if ms < epochMillisCutoff {
		ms *= 1000
	}
	if ms >= epochMaxMillis {
		return time.Time{}, false
	}
	sec := math.Floor(ms / 1000)
	nsec := math.Round((ms - sec*1000) * 1e6)
	return time.Unix(int64(sec), int64(nsec)).UTC(), true
}

// pct limita v a 0..100 e devolve como ponteiro (o provedor informou o
// percentual; fora da faixa é saturado, não anulado).
func pct(v float64) *float64 {
	v = math.Max(0, math.Min(100, v))
	return &v
}

// pctOf lê um percentual informado (número ou texto numérico) limitado a
// 0..100; ausente ou inválido → nil.
func pctOf(v any) *float64 {
	f, ok := asNumber(v)
	if !ok {
		return nil
	}
	return pct(f)
}

// secondsToDuration converte segundos em duração. Valor não positivo, não
// finito ou acima do que um int64 de nanossegundos representa → 0.
func secondsToDuration(secs float64) time.Duration {
	const maxSecs = float64(math.MaxInt64 / int64(time.Second))
	if !(secs > 0) || secs > maxSecs {
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}

// windowKind classifica uma duração de janela e dá o rótulo de exibição, igual
// para todos os provedores: 5h → ("5h"); 7d → ("semanal"); 28 a 31d →
// ("mensal"); qualquer outra → other, com a duração por extenso ("1h", "14d",
// "90m"); duração 0 (o provedor não informou) → other, "cota".
func windowKind(d time.Duration) (domain.QuotaWindowKind, string) {
	switch {
	case d == 5*time.Hour:
		return domain.QuotaWindow5h, "5h"
	case d == 7*24*time.Hour:
		return domain.QuotaWindowWeekly, "semanal"
	case d >= 28*24*time.Hour && d <= 31*24*time.Hour:
		return domain.QuotaWindowMonthly, "mensal"
	case d <= 0:
		return domain.QuotaWindowOther, "cota"
	}
	return domain.QuotaWindowOther, formatWindowLabel(d)
}

// formatWindowLabel escreve a duração na maior unidade em que é inteira:
// dias, horas, minutos ou segundos.
func formatWindowLabel(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", int64(d/(24*time.Hour)))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", int64(d/time.Hour))
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	return fmt.Sprintf("%ds", int64(d/time.Second))
}

// malformed é o erro de formato desconhecido: a resposta chegou (status 200)
// mas não havia janela legível. Nunca vira número.
func malformed(source string, status int) *domain.QuotaError {
	return &domain.QuotaError{
		Kind:   domain.QuotaErrMalformed,
		Source: source,
		Status: status,
		Msg:    "resposta da API de uso sem janela de cota legível",
	}
}
