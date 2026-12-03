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
//      Config V1 com OpenCode V2 instalado (major via `opencode --version`)
//      MIGRA o provider para o layout nativo V2: TODAS as options viram
//      settings (preserva apiKey/baseURL e customizações como headerTimeout),
//      npm → package nativo V2, modelos no schema V2, entrada V1 removida.
//      Pool sem suporte a opencode-v2 → fallback para o fluxo V1 SEM migrar.
//   5. Fail-safe: valida que a resposta é um mapa de modelos não-vazio
//      (rejeita a lista OpenAI {"object":"list"} de servidores sem suporte
//      ao format pedido) antes de alterar qualquer byte.
//   6. Reescreve a chave models do provider via jq (ou o provider inteiro,
//      na migração V1→V2), preservando todo o restante da configuração.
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

# Config V1 + OpenCode V2 instalado: além de atualizar os modelos, MIGRA o
# provider para o layout nativo V2 (providers/settings/package — ADR-0018).
# OpenCode V1 ou versão indetectável → mantém o layout V1 (que o V2 normaliza).
OC_MAJOR=''
if command -v opencode >/dev/null 2>&1; then
  OC_MAJOR=$(opencode --version 2>/dev/null | sed -nE 's/^[^0-9]*([0-9]+)\..*/\1/p' | head -n 1)
fi
MIGRATE_V2='false'
if [ "$LAYOUT" = 'v1' ] && [ -n "$OC_MAJOR" ] && [ "$OC_MAJOR" -ge 2 ]; then
  MIGRATE_V2='true'
fi

if [ "$LAYOUT" = 'v2' ] || [ "$MIGRATE_V2" = 'true' ]; then
  FORMAT='opencode-v2'
else
  FORMAT='opencode'
fi

fetch_models() {
  curl -fsSL -H "Authorization: Bearer $API_KEY" "${BASE_URL}/models?format=$1"
}
valid_models() {
  echo "$1" | jq -e 'type == "object" and .object != "list" and length > 0' >/dev/null
}

echo "Consultando o catálogo de modelos do pool (layout $LAYOUT)..."
MODELS=$(fetch_models "$FORMAT")

# Fail-safe: só grava se o payload for um mapa de modelos não-vazio. Rejeita
# a lista OpenAI {"object":"list",...} — resposta de servidor sem suporte ao
# format pedido. Durante uma migração, isso NÃO aborta: cai para o fluxo V1
# (atualiza modelos sem migrar), pois atualizar é o objetivo principal.
if ! valid_models "$MODELS" && [ "$MIGRATE_V2" = 'true' ]; then
  echo "Pool sem suporte a opencode-v2; mantendo layout V1 (sem migração)." >&2
  MIGRATE_V2='false'
  FORMAT='opencode'
  MODELS=$(fetch_models "$FORMAT")
fi

if ! valid_models "$MODELS"; then
  echo "Resposta inesperada do pool (não é um mapa de modelos). Config NÃO alterado." >&2
  exit 1
fi

if [ "$MIGRATE_V2" = 'true' ]; then
  # Migração V1 → V2: TODAS as options viram settings (preserva apiKey,
  # baseURL e customizações como headerTimeout), npm → package nativo V2,
  # modelos no schema V2. Remove a entrada V1 (e o bloco provider se esvaziar)
  # e garante $schema. Demais chaves do config são preservadas.
  jq --argjson models "$MODELS" \
     '.providers["llm-pool"] = {
        "package": "@opencode/ai/providers/openai-compatible",
        "name": (.provider["llm-pool"].name // "llm-pool"),
        "settings": (.provider["llm-pool"].options // {}),
        "models": $models
      }
      | del(.provider["llm-pool"])
      | (if .provider == {} then del(.provider) else . end)
      | .["$schema"] //= "https://opencode.ai/config.json"' \
     "$CONFIG_FILE" > "${CONFIG_FILE}.tmp" && mv "${CONFIG_FILE}.tmp" "$CONFIG_FILE"
  echo "Provider 'llm-pool' migrado para o layout OpenCode V2 (providers/settings)."
elif [ "$LAYOUT" = 'v2' ]; then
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
