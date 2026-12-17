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
		"$POOL_URL/api/web/me/tokens",
		"X-CSRF-Token",
		"$POOL_URL/api/models?format=",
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
