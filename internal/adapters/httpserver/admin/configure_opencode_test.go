package admin

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

// TestRenderConfigureOpencodeScript: o script interpola apenas POOL_URL e
// contém os passos essenciais (login em /web/login com CSRF, listagem e
// criação/revogação de tokens em api/web/me/tokens, decisão interativa
// quando já existe token 'opencode' ativo, fail-safe de modelos, layouts
// V1/V2 do provider 'llm-pool', backup e logout).
func TestRenderConfigureOpencodeScript(t *testing.T) {
	script, err := renderConfigureOpencodeScript(configureOpencodeScriptData{
		PoolURL: "https://pool.example.com",
	})
	if err != nil {
		t.Fatalf("renderConfigureOpencodeScript: %v", err)
	}
	s := string(script)

	for _, want := range []string{
		"set -euo pipefail",
		"'https://pool.example.com'",
		"$POOL_URL/web/login",
		"csrf_token",
		"$API_URL/web/me/tokens",
		"X-CSRF-Token",
		"$API_URL/models?format=",
		"opencode-v2",
		"/dev/tty",
		".bak-",
		"command -v jq",
		`.object != "list"`,
		"configure_provider",
		"llm-pool",
		"@ai-sdk/openai-compatible",
		"@opencode/ai/providers/openai-compatible",
		"$POOL_URL/web/logout",
		`select(.name=="opencode" and .status=="active")`,
		`test("^opencode(-[0-9]+)?$")`,
		"opencode-$((OPENCODE_ACTIVE + 1))",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q", want)
		}
	}
}

// TestRenderConfigureOpencodeScript_BaseURLAPI: regressão do #87 — o
// baseURL gravado no config do OpenCode é <pool>/api (mesmo valor que o
// script de convite escreve, via API_URL="${POOL_URL}/api"), usado nas
// chamadas /api/* de tokens/models e nos 4 blocos jq do configure_provider;
// login/logout permanecem na raiz ($POOL_URL/web/*, sem /api — roteado pelo
// composeHandler). Todas as asserções falham sobre o template anterior,
// que usava a base crua ($POOL_URL) no --arg base_url e /api no path.
func TestRenderConfigureOpencodeScript_BaseURLAPI(t *testing.T) {
	script, err := renderConfigureOpencodeScript(configureOpencodeScriptData{
		PoolURL: "https://pool.example.com",
	})
	if err != nil {
		t.Fatalf("renderConfigureOpencodeScript: %v", err)
	}
	s := string(script)

	// Positivas: só existem no script com o fix aplicado.
	for _, want := range []string{
		`API_URL="${POOL_URL}/api"`,
		`--arg base_url "$API_URL"`,
		`"$API_URL/models?format=$1"`,
		`"$API_URL/web/me/tokens"`,
		`"$API_URL/web/me/tokens/$EXISTING_ID"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q", want)
		}
	}

	// Negativa: a base crua não pode mais chegar ao jq (era a causa do 404
	// em <pool>/chat/completions — o config tinha baseURL sem /api).
	if strings.Contains(s, `--arg base_url "$POOL_URL"`) {
		t.Error(`script must not pass the raw base: --arg base_url "$POOL_URL"`)
	}

	// Login/logout seguem na raiz: presentes com $POOL_URL e ausentes em
	// $API_URL (que inclui /api e não roteia /web/*).
	for _, want := range []string{
		`"$POOL_URL/web/login"`,
		`"$POOL_URL/web/logout"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q (login/logout stay at the root)", want)
		}
	}
	if strings.Contains(s, `"$API_URL/web/login"`) || strings.Contains(s, `"$API_URL/web/logout"`) {
		t.Error("login/logout must not move to $API_URL (/web/* is routed without /api)")
	}
}

// TestRenderConfigureOpencodeScript_BashSyntax: o script renderizado passa em
// `bash -n` (syntax check). Pulado se bash não estiver disponível.
func TestRenderConfigureOpencodeScript_BashSyntax(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash não disponível; pulando syntax check")
	}
	// POOL_URL com caractere que exigiria escaping correto do shellQuote.
	script, err := renderConfigureOpencodeScript(configureOpencodeScriptData{
		PoolURL: "https://pool.example.com/with'quote",
	})
	if err != nil {
		t.Fatalf("renderConfigureOpencodeScript: %v", err)
	}
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = bytes.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\n%s\n--- script ---\n%s", err, out, script)
	}
}

// TestConfigureOpencodeScriptHandler: rota pública responde 200 com
// content-type de shellscript, sem exigir autenticação.
func TestConfigureOpencodeScriptHandler(t *testing.T) {
	a := NewApp(nil, &mockSessionStore{}, nil, true, "https://pool.example.com")
	h := a.Handler()

	req := httptest.NewRequest(http.MethodGet, "/setup/configure-opencode.sh", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/x-shellscript; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/x-shellscript", ct)
	}
	if !strings.Contains(rec.Body.String(), "'https://pool.example.com'") {
		t.Error("script should contain the pool URL (shell-quoted)")
	}
}
