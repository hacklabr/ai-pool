package admin

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"
)

// =============================================================================
// Ordenação da tabela de usuários (issue #59, RF-19).
//
// A ordem mora na URL (?sort=<coluna>&order=<asc|desc>): funciona sem
// JavaScript e um link copiado abre a mesma ordem. Coluna fora da whitelist
// ou ausente → "username asc" (Usuário A→Z); ordem inválida ou ausente com
// coluna válida → asc. Nunca retorna erro — a página sempre renderiza.
// =============================================================================

// userListRow é uma linha da tabela de usuários: o item admin (contrato do
// JSON de GET /api/web/admin/users, intocado) + as janelas de tokens da página.
type userListRow struct {
	userAdminListItem
	Tokens24h int64
	Tokens7d  int64
	Tokens30d int64
}

// usersSortSpec é a ordenação pedida na URL: coluna da whitelist + direção.
type usersSortSpec struct {
	Key   string
	Order string // "asc" | "desc"
}

// usersSortDefault é a ordenação padrão: Usuário A→Z (decisão do humano,
// 2026-12-14 — preserva o comportamento anterior da lista).
var usersSortDefault = usersSortSpec{Key: "username", Order: "asc"}

// usersSortColumnDef é a parte ESTÁTICA de uma coluna ordenável.
type usersSortColumnDef struct {
	Key   string // valor de ?sort= (whitelist)
	Label string // texto do cabeçalho

	// FirstDesc: primeira direção ao clicar num cabeçalho ainda não ordenado
	// (numéricas e datas → desc: maiores/mais recentes primeiro; texto → asc).
	FirstDesc bool
	// Numeric: cabeçalho alinhado à direita (as células de tokens idem).
	Numeric bool
}

// usersSortColumnDefs define as colunas ordenáveis NA ORDEM DA TABELA — o
// template renderiza o cabeçalho a partir desta lista. A coluna Ações fica
// fora (não ordenável).
var usersSortColumnDefs = [...]usersSortColumnDef{
	{Key: "username", Label: "Usuário"},
	{Key: "role", Label: "Role"},
	{Key: "status", Label: "Status"},
	{Key: "last_login", Label: "Último login", FirstDesc: true},
	{Key: "created_at", Label: "Criado em", FirstDesc: true},
	{Key: "tokens_24h", Label: "Tokens 24h", FirstDesc: true, Numeric: true},
	{Key: "tokens_7d", Label: "Tokens 7d", FirstDesc: true, Numeric: true},
	{Key: "tokens_30d", Label: "Tokens 30d", FirstDesc: true, Numeric: true},
}

// usersSortColumn é a coluna pré-computada para o template: a definição
// estática + o link do cabeçalho e a direção ativa nesta requisição.
type usersSortColumn struct {
	usersSortColumnDef

	URL      string // link do cabeçalho → próxima direção
	Dir      string // direção ativa nesta coluna: "" | "asc" | "desc"
	AriaSort string // valor de aria-sort: "none" | "ascending" | "descending"
}

// --- Parse de ?sort=&order= --------------------------------------------------

// parseUsersSort lê ?sort=&order= da request e normaliza (valores inválidos
// nunca viram erro — caem no padrão).
func parseUsersSort(r *http.Request) usersSortSpec {
	q := r.URL.Query()
	return normalizeUsersSort(q.Get("sort"), q.Get("order"))
}

// normalizeUsersSort é a parte pura do parse: case-insensitive, ignora espaços
// nas pontas. Coluna fora da whitelist ou vazia → padrão COMPLETO (inclusive a
// ordem, para "?sort=<lixo>&order=desc" continuar em Usuário A→Z); ordem
// inválida ou vazia com coluna válida → asc.
func normalizeUsersSort(sortKey, order string) usersSortSpec {
	sortKey = strings.ToLower(strings.TrimSpace(sortKey))
	if !slices.ContainsFunc(usersSortColumnDefs[:], func(d usersSortColumnDef) bool {
		return d.Key == sortKey
	}) {
		return usersSortDefault
	}
	spec := usersSortSpec{Key: sortKey, Order: "asc"}
	if strings.EqualFold(strings.TrimSpace(order), "desc") {
		spec.Order = "desc"
	}
	return spec
}

// --- Colunas para o template -------------------------------------------------

// usersSortColumnsFor monta as colunas para o template a partir da ordenação
// ativa: a coluna ativa recebe Dir/AriaSort e o link inverte a direção (um
// clique = troca asc↔desc); as demais ficam com aria-sort="none" e o link
// aponta para a direção inicial da coluna.
func usersSortColumnsFor(spec usersSortSpec) []usersSortColumn {
	cols := make([]usersSortColumn, len(usersSortColumnDefs))
	for i, def := range usersSortColumnDefs {
		col := usersSortColumn{usersSortColumnDef: def, AriaSort: "none"}
		next := "asc"
		switch {
		case def.Key == spec.Key:
			col.Dir = spec.Order
			col.AriaSort = usersAriaSort(spec.Order)
			next = usersToggleDir(spec.Order)
		case def.FirstDesc:
			next = "desc"
		}
		// Chave e ordem vêm só de constantes/whitelist — não precisam de escape.
		col.URL = "?sort=" + def.Key + "&order=" + next
		cols[i] = col
	}
	return cols
}

// usersToggleDir inverte a direção (o clique seguinte troca asc↔desc).
func usersToggleDir(order string) string {
	if order == "desc" {
		return "asc"
	}
	return "desc"
}

// usersAriaSort mapeia a direção ativa para o valor de aria-sort.
func usersAriaSort(order string) string {
	if order == "desc" {
		return "descending"
	}
	return "ascending"
}

// --- Comparador ----------------------------------------------------------------

// sortUsersRows ordena as linhas in-place pela especificação. O comparador é
// total (desempate por username), então a ordem nunca depende da entrada.
func sortUsersRows(rows []userListRow, spec usersSortSpec) {
	slices.SortStableFunc(rows, func(a, b userListRow) int {
		return compareUsersRows(a, b, spec)
	})
}

// compareUsersRows compara duas linhas pela coluna/direção pedidas; desempate
// sempre username asc.
func compareUsersRows(a, b userListRow, spec usersSortSpec) int {
	if c := compareUsersByColumn(a, b, spec); c != 0 {
		return c
	}
	return compareUsernames(a.Username, b.Username)
}

// compareUsersByColumn compara só pela coluna pedida. last_login aceita NULL e
// vai por ÚLTIMO nas duas direções — por isso tem comparador próprio, que só
// inverte a ordem entre dois valores presentes.
func compareUsersByColumn(a, b userListRow, spec usersSortSpec) int {
	if spec.Key == "last_login" {
		return compareOptionalTime(a.LastLogin, b.LastLogin, spec.Order == "desc")
	}
	var c int
	switch spec.Key {
	case "username":
		c = compareUsernames(a.Username, b.Username)
	case "role":
		c = strings.Compare(a.Role, b.Role)
	case "status":
		c = strings.Compare(a.Status, b.Status)
	case "created_at":
		c = a.CreatedAt.Compare(b.CreatedAt)
	case "tokens_24h":
		c = cmp.Compare(a.Tokens24h, b.Tokens24h)
	case "tokens_7d":
		c = cmp.Compare(a.Tokens7d, b.Tokens7d)
	case "tokens_30d":
		c = cmp.Compare(a.Tokens30d, b.Tokens30d)
	default:
		// Defensivo: a whitelist do parse nunca deixa chegar aqui.
		c = compareUsernames(a.Username, b.Username)
	}
	if spec.Order == "desc" {
		c = -c
	}
	return c
}

// compareOptionalTime ordena *time.Time com NULL por último NAS DUAS direções;
// entre dois valores presentes aplica a direção pedida.
func compareOptionalTime(a, b *time.Time, desc bool) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	c := a.Compare(*b)
	if desc {
		c = -c
	}
	return c
}

// compareUsernames ordena A→Z sem diferenciar maiúsculas (alice < Bob < carol,
// como a collation do banco fazia); em empate assim, desempata pelo texto
// exato — a ordem é total.
func compareUsernames(a, b string) int {
	if c := strings.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}
