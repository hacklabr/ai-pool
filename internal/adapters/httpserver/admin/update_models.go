package admin

import (
	"bytes"
	"fmt"
	"net/http"
	texttemplate "text/template"
)

// =============================================================================
// GET /setup/update-models.sh — script público de atualização do catálogo no
// cliente OpenCode (RF-13).
//
// O script (curl | bash):
//   1. Lê ~/.config/opencode/opencode.json (ou $OPENCODE_CONFIG).
//   2. Detecta o layout do provider 'llm-pool' pelo próprio arquivo:
//      V2 (providers/settings, nativo) ou V1 (provider/options, legado).
//      Extrai apiKey/baseURL do lugar correspondente (ausentes → mensagem
//      amigável instruindo rodar o instalador; nunca ecoa o token).
//   3. Faz backup do arquivo (opencode.json.bak-<timestamp>).
//   4. Chama GET {baseURL}/models?format=opencode-v2 (layout V2) ou
//      ?format=opencode (layout V1) com o token lido — ADR-0018: modelos V1
//      gravados num bloco V2 fazem o OpenCode descartar o provider inteiro.
//   5. Fail-safe: valida que a resposta é um mapa de modelos não-vazio
//      (rejeita a lista OpenAI {"object":"list"} de servidores sem suporte
//      ao format pedido) antes de alterar qualquer byte.
//   6. Reescreve APENAS a chave models do provider via jq, preservando todo
//      o restante da configuração.
//
// Rota pública por construção: o script não carrega nenhum segredo — o token
// sai do arquivo local do próprio usuário. O único valor interpolado é
// POOL_URL (AIPP_PUBLIC_URL, com fallback scheme+Host), escapado com
// shellQuote (mesmo padrão do invite).
// =============================================================================

// handleUpdateModelsScript serve o script bash de atualização de modelos.
func (a *App) handleUpdateModelsScript(w http.ResponseWriter, r *http.Request) {
	script, err := renderUpdateModelsScript(updateModelsScriptData{
		PoolURL: a.publicInviteURL(r),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(script)
}

// updateModelsScriptData é o contexto para renderização do script bash.
type updateModelsScriptData struct {
	PoolURL string
}

// renderUpdateModelsScript gera o script bash de atualização.
// text/template + shellQuote (mesmo padrão de renderInviteScript).
func renderUpdateModelsScript(data updateModelsScriptData) ([]byte, error) {
	const tpl = `#!/usr/bin/env bash
set -euo pipefail

# -----------------------------------------------------------------------------
# AI Provider Pool — atualiza a lista de modelos do provider 'llm-pool' no
# OpenCode, sem editar arquivo e sem digitar token.
# Suporta os dois layouts de config: V1 (provider/options, legado) e
# V2 (providers/settings, nativo) — ADR-0018.
# -----------------------------------------------------------------------------

POOL_URL={{shellQuote .PoolURL}}
CONFIG_FILE="${OPENCODE_CONFIG:-${HOME}/.config/opencode/opencode.json}"

if ! command -v jq >/dev/null 2>&1; then
  echo "Erro: jq é necessário para este script. Instale jq e tente novamente." >&2
  exit 1
fi

if [ ! -f "$CONFIG_FILE" ]; then
  echo "Arquivo de configuração não encontrado: $CONFIG_FILE" >&2
  echo "Rode o instalador do pool primeiro (curl -fsSL $POOL_URL/invite/<token> | bash)." >&2
  exit 1
fi

# Detecta o layout pelo próprio arquivo: V2 (providers/settings) tem
# precedência; V1 (provider/options) é o formato legado. O layout define
# também o schema dos modelos buscados no pool — misturar modelos V1 num
# bloco V2 faz o OpenCode descartar o provider inteiro como malformado.
if jq -e '.providers["llm-pool"] | type == "object"' "$CONFIG_FILE" >/dev/null; then
  LAYOUT='v2'
  API_KEY=$(jq -r '.providers["llm-pool"].settings.apiKey // empty' "$CONFIG_FILE")
  BASE_URL=$(jq -r '.providers["llm-pool"].settings.baseURL // empty' "$CONFIG_FILE")
elif jq -e '.provider["llm-pool"] | type == "object"' "$CONFIG_FILE" >/dev/null; then
  LAYOUT='v1'
  API_KEY=$(jq -r '.provider["llm-pool"].options.apiKey // empty' "$CONFIG_FILE")
  BASE_URL=$(jq -r '.provider["llm-pool"].options.baseURL // empty' "$CONFIG_FILE")
else
  echo "Provider 'llm-pool' não configurado em $CONFIG_FILE." >&2
  echo "Rode o instalador do pool primeiro (curl -fsSL $POOL_URL/invite/<token> | bash)." >&2
  exit 1
fi

if [ -z "$API_KEY" ] || [ -z "$BASE_URL" ]; then
  echo "Provider 'llm-pool' sem apiKey/baseURL em $CONFIG_FILE." >&2
  echo "Rode o instalador do pool primeiro (curl -fsSL $POOL_URL/invite/<token> | bash)." >&2
  exit 1
fi

BACKUP_FILE="${CONFIG_FILE}.bak-$(date +%Y%m%d-%H%M%S)"
cp "$CONFIG_FILE" "$BACKUP_FILE"

if [ "$LAYOUT" = 'v2' ]; then
  FORMAT='opencode-v2'
else
  FORMAT='opencode'
fi

echo "Consultando o catálogo de modelos do pool (layout $LAYOUT)..."
MODELS=$(curl -fsSL -H "Authorization: Bearer $API_KEY" "${BASE_URL}/models?format=$FORMAT")

# Fail-safe: só grava se o payload for um mapa de modelos não-vazio. Rejeita
# a lista OpenAI {"object":"list",...} — resposta de servidor sem suporte ao
# format pedido. Melhor falhar sem alterar nada do que produzir um
# opencode.json inválido (provider descartado pelo OpenCode).
if ! echo "$MODELS" | jq -e 'type == "object" and .object != "list" and length > 0' >/dev/null; then
  echo "Resposta inesperada do pool (não é um mapa de modelos). Config NÃO alterado." >&2
  exit 1
fi

if [ "$LAYOUT" = 'v2' ]; then
  jq --argjson models "$MODELS" \
     '.providers["llm-pool"].models = $models' \
     "$CONFIG_FILE" > "${CONFIG_FILE}.tmp" && mv "${CONFIG_FILE}.tmp" "$CONFIG_FILE"
else
  jq --argjson models "$MODELS" \
     '.provider["llm-pool"].models = $models' \
     "$CONFIG_FILE" > "${CONFIG_FILE}.tmp" && mv "${CONFIG_FILE}.tmp" "$CONFIG_FILE"
fi

echo "Modelos atualizados com sucesso em $CONFIG_FILE"
echo "Backup salvo em $BACKUP_FILE"
`
	tmpl, err := texttemplate.New("update-models").Funcs(texttemplate.FuncMap{
		"shellQuote": shellQuote,
	}).Parse(tpl)
	if err != nil {
		return nil, fmt.Errorf("parse update-models script template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute update-models script template: %w", err)
	}
	return buf.Bytes(), nil
}
