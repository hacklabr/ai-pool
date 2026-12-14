package admin

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
	webassets "github.com/hacklabr/ai-pool/web"
)

// =============================================================================
// Testes de RENDERIZAÇÃO (saída HTML) das páginas de uso (issue #44).
//
// templates_test.go só valida parse + marcações soltas. Aqui o payload que os
// gráficos consomem é de fato extraído do HTML e parseado, como o JS do
// navegador faria — é o que captura JSON embutido inválido e expressões
// Alpine que referenciam mágicas inexistentes.
//
// Os structs de conteúdo têm os MESMOS nomes de campo dos structs locais dos
// handlers (detailContent em user_detail.go, dashboardContent em pages.go):
// os tipos são locais às funções, então não dá para importá-los — o template
// resolve por nome de campo.
// =============================================================================

// renderTestRenderer carrega o renderer a partir do embed.FS do pacote web
// (mesmo caminho do NewTemplateRenderer em produção).
func renderTestRenderer(t *testing.T) *templateRenderer {
	t.Helper()
	r, err := NewTemplateRenderer(webassets.TemplatesFS())
	if err != nil {
		t.Fatalf("NewTemplateRenderer failed: %v", err)
	}
	return r
}

// renderTestPage renderiza uma página com uma sessão admin fictícia (o layout
// dereferencia .User.Username/.User.Role nos partials) e devolve o HTML.
func renderTestPage(t *testing.T, r *templateRenderer, page, activeNav string, content any) string {
	t.Helper()
	sess := &sessionContext{
		SessionID: "sess-test", CSRFToken: "test-csrf",
		UserID: 1, OrgID: 1, Username: "admin", Role: "admin",
	}
	rec := httptest.NewRecorder()
	data := pageData{
		Title: "Test — AI Provider Pool", ActiveNav: activeNav,
		User: sess, CSRFToken: sess.CSRFToken, Content: content,
	}
	if err := r.renderPage(rec, page, data); err != nil {
		t.Fatalf("render %s: %v", page, err)
	}
	return rec.Body.String()
}

// extractBetween devolve o texto entre a primeira ocorrência de open e o
// próximo close. Falha o teste se qualquer marcador estiver ausente.
func extractBetween(t *testing.T, out, open, close string) string {
	t.Helper()
	start := strings.Index(out, open)
	if start < 0 {
		t.Fatalf("marcador de abertura %q ausente no HTML", open)
	}
	start += len(open)
	end := strings.Index(out[start:], close)
	if end < 0 {
		t.Fatalf("marcador de fechamento %q ausente após %q", close, open)
	}
	return out[start : start+end]
}

// TestRenderUserDetail_HourlyJSONIsValid: o bloco
// <script id="user-hourly-data" type="application/json"> precisa conter JSON
// válido no shape de LINHAS que o JS da página lê (r[0]=ms, r[1]=requisições,
// r[2]=tokens, r[3]=cacheados). Antes da correção:
//   - o template concatenava o Unix em segundos com um literal "000"; o
//     auto-escaping de html/template em contexto JS padeia números com
//     espaços (" 1797242400 000"), gerando JSON inválido — o JSON.parse
//     abortava o script e o gráfico "Utilização por hora" ficava em branco;
//   - e o array era PLANO ([ms, req, tokens, cacheados, ms, ...]), enquanto
//     o JS itera linhas — mascarado pelo erro de sintaxe.
//
// O timestamp agora sai de UnixMilli (um único número) e cada bucket vira um
// sub-array.
func TestRenderUserDetail_HourlyJSONIsValid(t *testing.T) {
	r := renderTestRenderer(t)
	h1 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	h2 := h1.Add(time.Hour)

	// Espelha detailContent (user_detail.go) — mesmos nomes de campo.
	content := struct {
		User       *domain.User
		Totals     postgres.DashboardTotals
		Hourly     []postgres.HourlyRow
		KeyUsage   []postgres.KeyUsageRow
		FromHourly time.Time
		ToHourly   time.Time
	}{
		User: &domain.User{
			ID: 7, Username: "ana", Role: domain.RoleUser,
			Status: domain.UserStatusActive, CreatedAt: h1,
		},
		Totals: postgres.DashboardTotals{RequestCount: 2, TotalTokens: 300, CachedTokens: 50, NonCachedTokens: 250},
		Hourly: []postgres.HourlyRow{
			{BucketHour: h1, RequestCount: 1, TotalTokens: 100, CachedTokens: 10},
			{BucketHour: h2, RequestCount: 1, TotalTokens: 200, CachedTokens: 40},
		},
		KeyUsage: []postgres.KeyUsageRow{{
			KeyID: 3, Label: "chave-a", RequestCount: 2,
			TotalTokens: 300, NonCachedTokens: 250, CachedTokens: 50,
		}},
		FromHourly: h1, ToHourly: h2,
	}
	out := renderTestPage(t, r, "pages/user_detail.html", "users", content)

	payload := extractBetween(t, out,
		`<script id="user-hourly-data" type="application/json">`, `</script>`)
	var rows [][]int64
	if err := json.Unmarshal([]byte(payload), &rows); err != nil {
		t.Fatalf("JSON embutido do gráfico horário é inválido (%v): %q", err, payload)
	}
	if len(rows) != 2 {
		t.Fatalf("linhas = %d, want 2: %v", len(rows), rows)
	}
	for i, want := range content.Hourly {
		got := rows[i]
		if len(got) != 4 {
			t.Fatalf("linha %d tem %d colunas, want 4 (ms, requisições, tokens, cacheados): %v", i, len(got), got)
		}
		if got[0] != want.BucketHour.UnixMilli() {
			t.Errorf("linha %d: timestamp = %d, want %d (BucketHour.UnixMilli)", i, got[0], want.BucketHour.UnixMilli())
		}
		if got[1] != want.RequestCount || got[2] != want.TotalTokens || got[3] != want.CachedTokens {
			t.Errorf("linha %d = %v, want [%d %d %d %d]", i, got,
				want.BucketHour.UnixMilli(), want.RequestCount, want.TotalTokens, want.CachedTokens)
		}
	}
}

// TestRenderDashboard_ChartsInitWithoutWire: os 3 gráficos do dashboard são
// disparados por x-init="loadChart($el)". O template passava também `$wire` —
// mágica do Livewire (PHP) que não existe neste app Go — e o Alpine lançava
// ReferenceError antes de chamar loadChart, deixando os 3 gráficos em branco
// (issue #44). A saída não pode conter `$wire` e deve conter a chamada correta
// 3 vezes.
func TestRenderDashboard_ChartsInitWithoutWire(t *testing.T) {
	r := renderTestRenderer(t)
	from := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)

	// Espelha dashboardContent (pages.go) — mesmos nomes de campo.
	content := struct {
		From          time.Time
		To            time.Time
		Totals        any
		SeriesByUser  any
		SeriesByProv  any
		SeriesByModel any
	}{
		From: from, To: to,
		Totals: postgres.DashboardTotals{RequestCount: 10, TotalTokens: 4555200681, CachedTokens: 74261798},
		SeriesByUser: []postgres.DashboardRollupRow{{
			GroupKey: "ana", RequestCount: 10, TotalTokens: 4555200681, CachedTokens: 74261798,
		}},
		SeriesByProv:  []postgres.DashboardRollupRow{{GroupKey: "zai", RequestCount: 10, TotalTokens: 4555200681}},
		SeriesByModel: []postgres.DashboardRollupRow{{GroupKey: "glm-4.6", RequestCount: 10, TotalTokens: 4555200681}},
	}
	out := renderTestPage(t, r, "pages/dashboard.html", "dashboard", content)

	if strings.Contains(out, "$wire") {
		t.Errorf("dashboard renderizado ainda referencia $wire (Livewire) — o Alpine lançaria ReferenceError")
	}
	if got := strings.Count(out, `x-init="loadChart($el)"`); got != 3 {
		t.Errorf("x-init=\"loadChart($el)\" aparece %d vezes, want 3 (usuário, provedor, modelo)", got)
	}
	// Os 3 canvases continuam presentes e com o componente Alpine correto.
	for _, id := range []string{"chart-by-user", "chart-by-provider", "chart-by-model"} {
		if !strings.Contains(out, `id="`+id+`"`) {
			t.Errorf("canvas #%s ausente no HTML", id)
		}
	}
	if got := strings.Count(out, `x-data="echartsInit({`); got != 3 {
		t.Errorf("x-data=\"echartsInit({ aparece %d vezes, want 3", got)
	}
}

// TestRenderUsagePages_TokensInMillions (issue #44, MTokens): nas 4 páginas
// de uso os tokens aparecem em MILHÕES nos KPIs/tabelas (fmtMTokens) com o
// valor EXATO no atributo title (fmtNumber); requisições e erros continuam
// inteiros. Em my_usage a série inicial embutida continua JSON válido com o
// número CRU — a divisão por 1e6 é feita no JS, nunca no literal.
func TestRenderUsagePages_TokensInMillions(t *testing.T) {
	r := renderTestRenderer(t)
	from := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	totals := postgres.DashboardTotals{
		RequestCount: 1234, TotalTokens: 4555200681, CachedTokens: 74261798,
		NonCachedTokens: 1627943371, ErrorCount: 3,
	}
	series := []postgres.DashboardRollupRow{
		{GroupKey: "glm-4.6", RequestCount: 1000, TotalTokens: 4555200681, CachedTokens: 74261798},
		{GroupKey: "glm-4.5-air", RequestCount: 234, TotalTokens: 5200000, CachedTokens: 500000},
	}

	type page struct {
		name      string
		activeNav string
		content   any
	}
	dashboard := struct {
		From          time.Time
		To            time.Time
		Totals        any
		SeriesByUser  any
		SeriesByProv  any
		SeriesByModel any
	}{From: from, To: to, Totals: totals, SeriesByUser: series, SeriesByProv: series, SeriesByModel: series}

	usageStats := struct {
		Filter        usageStatsFilter
		FormModel     string
		SelUserID     int64
		SelKeyID      int64
		SelProviderID int64
		Users         []usageStatsOption
		Keys          []usageStatsOption
		Providers     []usageStatsOption
		Models        []usageStatsOption
		Totals        any
		Retention     int
	}{
		Filter: usageStatsFilter{From: from, To: to, Preset: "7d"},
		Totals: postgres.UsageStatsTotals{
			RequestCount: 1234, TotalTokens: 4555200681, CachedTokens: 74261798,
			NonCachedTokens: 1627943371, ErrorCount: 3, LatencyAvgMS: 1234, LatencyMaxMS: 9999,
		},
		Retention: 90,
	}

	userDetail := struct {
		User       *domain.User
		Totals     postgres.DashboardTotals
		Hourly     []postgres.HourlyRow
		KeyUsage   []postgres.KeyUsageRow
		FromHourly time.Time
		ToHourly   time.Time
	}{
		User:   &domain.User{ID: 7, Username: "ana", Role: domain.RoleUser, Status: domain.UserStatusActive, CreatedAt: from},
		Totals: totals,
		KeyUsage: []postgres.KeyUsageRow{{
			KeyID: 3, Label: "chave-a", RequestCount: 1234, TotalTokens: 74261798,
			NonCachedTokens: 1627943371, CachedTokens: 5200000,
		}},
		FromHourly: from, ToHourly: to,
	}

	myUsage := struct {
		From          time.Time
		To            time.Time
		Totals        any
		SeriesByModel any
	}{From: from, To: to, Totals: totals, SeriesByModel: series}

	pages := []page{
		{"pages/dashboard.html", "dashboard", dashboard},
		{"pages/usage_stats.html", "usage", usageStats},
		{"pages/user_detail.html", "users", userDetail},
		{"pages/my_usage.html", "my-usage", myUsage},
	}
	// Comuns às 4 páginas: KPIs em MTokens + valor exato no title; requisições
	// continuam inteiro com agrupamento pt-BR (my_usage usa id no span —
	// verificado no bloco específico abaixo).
	commonWant := []string{
		"MTokens consumidos",
		`title="4.555.200.681 tokens">4.555<`,
		"MTokens economizados",
		`title="74.261.798 tokens">74<`,
	}
	for _, p := range pages {
		out := renderTestPage(t, r, p.name, p.activeNav, p.content)
		for _, want := range commonWant {
			if !strings.Contains(out, want) {
				t.Errorf("%s: ausente %q", p.name, want)
			}
		}
		if p.name != "pages/my_usage.html" && !strings.Contains(out, `c-stat-card__value">1.234<`) {
			t.Errorf("%s: requisições deveriam exibir 1.234 como inteiro pt-BR", p.name)
		}
		// O inteiro cru de tokens nunca aparece como texto — só dentro do
		// atributo title (valor exato).
		if strings.Contains(out, ">4.555.200.681<") || strings.Contains(out, ">74.261.798<") {
			t.Errorf("%s: valor cru de tokens exposto como texto em vez de MTokens", p.name)
		}
	}

	// Página-specifics.
	// Em todos os eixos de valor de MTokens: rótulos pt-BR (fmtTick), nome no
	// MEIO do eixo (nameLocation 'middle' — 'end' cortava o nome na borda
	// direita dos gráficos horizontais) e margens do grid reservando o nome.
	out := renderTestPage(t, r, "pages/usage_stats.html", "usage", usageStats)
	for _, want := range []string{
		"p.total_tokens / 1e6", "r.total_tokens / 1e6",
		"name: 'MTokens', nameLocation: 'middle', nameGap: nameGap",
		"axisLabel: { formatter: fmtTick }",
		"grid: { left: 64, right: '4%', bottom: '3%', containLabel: true }",
		"yAxis: [\n            mValueAxis(52),",
		"xAxis: horizontal ? mValueAxis(28) : { type: 'category', data: labels }",
		"bottom: horizontal ? 44 : '3%'",
		// Eixo de requisições: inteiro pt-BR (sem frações).
		"name: 'Req', minInterval: 1", "axisLabel: { formatter: fmtInt }",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage_stats: ausente %q", want)
		}
	}
	out = renderTestPage(t, r, "pages/dashboard.html", "dashboard", dashboard)
	for _, want := range []string{
		"s[config.metric] / 1e6", "valueFormatter: fmtM",
		"type: 'value', name: 'MTokens', nameLocation: 'middle', nameGap,",
		"axisLabel: { formatter: fmtTick }",
		"xAxis: horizontal ? valueAxis(28) : { type: 'category', data: labels }",
		"yAxis: horizontal ? { type: 'category', data: labels } : valueAxis(52)",
		"grid: { left: horizontal ? '3%' : 64, right: '4%', bottom: horizontal ? 44 : '3%'",
		// Donut: nomes na legenda do rodapé, só o percentual dentro das fatias.
		"legend: { bottom: 0, type: 'scroll' }", "minShowLabelAngle: 8",
		"label: { show: true, position: 'inside', formatter: '{d}%', overflow: 'none' }",
		"labelLine: { show: false }",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard: ausente %q", want)
		}
	}
	if strings.Contains(out, `formatter: '{b}\n{d}%'`) {
		t.Errorf("dashboard: rótulo externo do donut (truncado no card estreito) não deveria existir")
	}
	out = renderTestPage(t, r, "pages/user_detail.html", "users", userDetail)
	for _, want := range []string{
		"MTokens não cacheados", `title="1.627.943.371 tokens">1.628<`,
		"Tokens consumidos (M)", "Não cacheados (M)", "Em cache (M)",
		`title="5.200.000 tokens">5,2<`, // tabela: 5,2 M com exato no title
		"raw.map(r => r[2] / 1e6)",
		// Eixo direito: nome no meio + grid.right para rótulos e nome.
		"{ type: 'value', name: 'MTokens', nameLocation: 'middle', nameGap: 56,\n        axisLabel: { formatter: fmtTick } }",
		"grid: { left: 50, right: 72, top: 30, bottom: 60 }",
		// Eixo de requisições: inteiro pt-BR.
		"{ type: 'value', name: 'Requisições', minInterval: 1, axisLabel: { formatter: fmtInt } }",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("user_detail: ausente %q", want)
		}
	}
	out = renderTestPage(t, r, "pages/my_usage.html", "my-usage", myUsage)
	for _, want := range []string{
		"MTokens não cacheados", "Distribuição por modelo (MTokens)",
		`id="kpi-requests">1.234<`, `id="kpi-errors">3<`,
		"nfM.format((raw || 0) / 1e6)", "r.value / 1e6", "r.total_tokens / 1e6",
		"new Intl.NumberFormat('pt-BR', { maximumFractionDigits: 1 })",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("my_usage: ausente %q", want)
		}
	}
	// Série inicial embutida: JSON válido com os números CRUS (a divisão por
	// 1e6 é no JS) — mesmo mecanismo de extração do teste do gráfico horário.
	payload := extractBetween(t, out, `<script id="my-usage-initial" type="application/json">`, `</script>`)
	var initial []struct {
		Name  string `json:"name"`
		Value int64  `json:"value"`
	}
	if err := json.Unmarshal([]byte(payload), &initial); err != nil {
		t.Fatalf("JSON embutido da série inicial é inválido (%v): %q", err, payload)
	}
	if len(initial) != len(series) {
		t.Fatalf("série inicial com %d itens, want %d", len(initial), len(series))
	}
	for i, s := range series {
		if initial[i].Name != s.GroupKey || initial[i].Value != s.TotalTokens {
			t.Errorf("série inicial[%d] = %+v, want {%s %d}", i, initial[i], s.GroupKey, s.TotalTokens)
		}
	}
}
