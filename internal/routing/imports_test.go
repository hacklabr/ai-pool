package routing

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// =============================================================================
// Teste estrutural (RF-21, ADR-0004): o pacote routing é o hot path da
// escolha de chave, da ocupação e da espera — não pode depender de cliente
// HTTP, de driver de banco nem de sql. Importa net/http só pelas constantes
// e tipos de status (ClassifyStatusCode, IsConcurrencyRefusal, o contrato do
// chain), nunca por um cliente: nenhuma chamada de rede ou banco entra na
// escolha de chave nem na espera.
// =============================================================================

// forbiddenImports são prefixos de pacote que o routing nunca pode importar.
var forbiddenImports = []string{
	"github.com/jackc/pgx",
	"database/sql",
	"github.com/lib/pq",
	"net/http/httputil",
}

// forbiddenHTTPSelectors são membros de net/http que fazem I/O de rede: um
// cliente, uma requisição feita, um transporte.
var forbiddenHTTPSelectors = []string{
	"Client", "DefaultClient", "DefaultTransport", "RoundTripper",
	"Get", "Post", "PostForm", "Head",
}

// TestRoutingPackageImportsNoHTTPClientNorDatabase varre os fontes NÃO-teste
// do pacote (os testes usam httptest à vontade) e falha se algum importar um
// driver de banco ou usar um cliente HTTP de net/http.
func TestRoutingPackageImportsNoHTTPClientNorDatabase(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("ParseFile %s: %v", file, err)
		}
		httpAlias := "http"
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			for _, bad := range forbiddenImports {
				if strings.HasPrefix(path, bad) {
					t.Errorf("%s importa %q — o routing não pode depender de banco/cliente HTTP", file, path)
				}
			}
			if path == "net/http" && imp.Name != nil {
				httpAlias = imp.Name.Name
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != httpAlias {
				return true
			}
			for _, bad := range forbiddenHTTPSelectors {
				if sel.Sel.Name == bad {
					t.Errorf("%s usa http.%s — cliente/transporte HTTP no hot path do routing", file, bad)
				}
			}
			return true
		})
	}
}
