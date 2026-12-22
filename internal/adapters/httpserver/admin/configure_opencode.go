package admin

import (
	"bytes"
	"fmt"
	"net/http"
	texttemplate "text/template"
)

// =============================================================================
// GET /setup/configure-opencode.sh — script público de configuração do
// cliente OpenCode a partir de uma conta EXISTENTE (RF-23). Para criar conta
// nova, use o script de convite (/invite/{token}, RF-06).
//
// O script (curl | bash):
//   1. Pede usuário e senha no terminal (via /dev/tty — o stdin do pipe do
//      curl não é o teclado) e faz POST /web/login com cookie jar temporário
//      (até 3 tentativas; a senha nunca é ecoada nem logada e o cookie jar
//      é destruído no fim).
//   2. Extrai o CSRF do csrf_token da resposta do login e garante um token
//      ativo para o OpenCode: sem 'opencode' ativo → cria com esse nome;
//      com 'opencode' ativo → pergunta no terminal entre revogar+recriar e
//      criar sufixo ('opencode-2', 'opencode-3', …; Enter = sufixo). A
//      decisão existe porque o segredo de um token não é recuperável — o
//      servidor só guarda o HMAC, o segredo só existe na máquina onde o
//      token nasceu. Só tokens ATIVOS contam como existentes (revogado não
//      impede recriar o nome); o nome novo é sempre calculado da lista
//      fresca de tokens ativos, sem colisão de sufixos.
//   3. Busca o catálogo (GET /api/models?format=opencode-v2 ou
//      ?format=opencode) com o token novo e o fail-safe do RF-13: rejeita
//      lista OpenAI/payload vazio antes de alterar qualquer byte. O layout
//      V1/V2 segue a versão do OpenCode instalado (major ≥ 2 e payload V2
//      válido → V2; caso contrário V1 — mesma regra do convite, ADR-0018).
//      Falha HTTP no fetch aborta sem tocar no config.
//   4. Faz backup prévio do config quando ele existe, grava o provider
//      'llm-pool' com baseURL = <pool>/api (mesma escrita jq do convite:
//      V1 provider/options/npm e V2 providers/settings/package,
//      preservando o restante do arquivo) e faz logout best-effort ao
//      terminar.
//
// Rota pública por construção: o script não carrega nenhum segredo — as
// credenciais são digitadas no terminal e o token de API nasce na sessão.
// O único valor interpolado é POOL_URL (AIPP_PUBLIC_URL, com fallback
// scheme+Host), escapado com shellQuote (mesmo padrão do invite); o script
// deriva API_URL="${POOL_URL}/api" — usada nas chamadas /api/* (tokens,
// models) e como baseURL gravado no config (<pool>/api, mesmo valor que o
// convite escreve). Login/logout seguem na raiz ($POOL_URL/web/*).
// =============================================================================

// handleConfigureOpencodeScript serve o script bash de configuração do
// OpenCode a partir de conta existente.
func (a *App) handleConfigureOpencodeScript(w http.ResponseWriter, r *http.Request) {
	script, err := renderConfigureOpencodeScript(configureOpencodeScriptData{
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

// configureOpencodeScriptData é o contexto para renderização do script bash.
type configureOpencodeScriptData struct {
	PoolURL string
}

// renderConfigureOpencodeScript gera o script bash de configuração.
// text/template + shellQuote (mesmo padrão de renderInviteScript).
func renderConfigureOpencodeScript(data configureOpencodeScriptData) ([]byte, error) {
	const tpl = `#!/usr/bin/env bash
set -euo pipefail

# -----------------------------------------------------------------------------
# AI Provider Pool — configura o OpenCode a partir de uma conta EXISTENTE
# (login). Para criar conta nova, use o script de convite do pool.
# Requer jq. Pede usuário e senha no terminal; cria/garante um token ativo
# 'opencode' e grava o provider 'llm-pool' no config do OpenCode (layout V1
# ou V2 conforme a versão instalada — ADR-0018) com baseURL = <pool>/api
# (mesmo valor que o convite grava) e backup prévio.
# -----------------------------------------------------------------------------

POOL_URL={{shellQuote .PoolURL}}
# Endpoints /api/* (tokens, models) e o baseURL gravado no config do
# OpenCode — mesmo valor que o script de convite escreve (<pool>/api).
API_URL="${POOL_URL}/api"
CONFIG_FILE="${OPENCODE_CONFIG:-${HOME}/.config/opencode/opencode.json}"

if ! command -v jq >/dev/null 2>&1; then
  echo "Erro: jq é necessário para este script. Instale jq e tente novamente." >&2
  exit 1
fi

# Cookie jar da sessão em diretório temporário, destruído no fim (EXIT).
TMPDIR_SESSION=$(mktemp -d)
chmod 700 "$TMPDIR_SESSION"
trap 'rm -rf "$TMPDIR_SESSION"' EXIT
JAR="$TMPDIR_SESSION/cookies"
LOGIN_BODY="$TMPDIR_SESSION/login.json"

# -----------------------------------------------------------------------------
# Login (até 3 tentativas).
# < /dev/tty é necessário porque curl|bash conecta stdin ao pipe do curl,
# não ao terminal. Sem isso, read lê do pipe (vazio) em vez do teclado.
# A senha é lida sem eco (-s), enviada só no body JSON-escapado e limpa da
# memória logo após o POST — nunca ecoada nem logada.
# -----------------------------------------------------------------------------
ATTEMPTS_LEFT=3
while true; do
  read -rp "Usuário: " USERNAME < /dev/tty
  read -rsp "Senha: " PASSWORD < /dev/tty
  echo

  HTTP_CODE=$(curl -sS -o "$LOGIN_BODY" -c "$JAR" -w '%{http_code}' \
    -X POST "$POOL_URL/web/login" \
    -H "Content-Type: application/json" \
    -d "{\"username\":$(printf '%s' "$USERNAME" | jq -Rs .),\"password\":$(printf '%s' "$PASSWORD" | jq -Rs .)}") \
    || { echo "Erro: falha de rede ao contactar $POOL_URL. Abortando." >&2; exit 1; }
  unset PASSWORD

  if [ "$HTTP_CODE" = '200' ]; then
    break
  elif [ "$HTTP_CODE" = '401' ]; then
    ATTEMPTS_LEFT=$((ATTEMPTS_LEFT - 1))
    if [ "$ATTEMPTS_LEFT" -gt 0 ]; then
      echo "Usuário ou senha inválidos. Tentativas restantes: $ATTEMPTS_LEFT."
    else
      echo "Usuário ou senha inválidos." >&2
      echo "Número máximo de 3 tentativas esgotado. Abortando." >&2
      exit 1
    fi
  else
    echo "Erro inesperado no login (HTTP $HTTP_CODE). Abortando." >&2
    exit 1
  fi
done
unset USERNAME PASSWORD

# CSRF da sessão: vem no csrf_token da resposta do login e coincide com o
# cookie gravado no jar — exigido pelas mutações da API (double-submit).
CSRF=$(jq -r '.csrf_token // empty' "$LOGIN_BODY")
if [ -z "$CSRF" ]; then
  echo "Erro: resposta de login sem token CSRF. Abortando." >&2
  exit 1
fi

# -----------------------------------------------------------------------------
# Garante um token ativo para o OpenCode.
# -----------------------------------------------------------------------------
TOKENS=$(curl -fsS -b "$JAR" "$API_URL/web/me/tokens") \
  || { echo "Erro: falha ao listar os tokens da conta. Abortando." >&2; exit 1; }

# Ativo existente com o nome 'opencode' (revogado não conta).
EXISTING=$(echo "$TOKENS" | jq -c '[.tokens[] | select(.name=="opencode" and .status=="active")] | .[0] // empty')

if [ -n "$EXISTING" ]; then
  EXISTING_ID=$(echo "$EXISTING" | jq -r '.id')
  EXISTING_NAME=$(echo "$EXISTING" | jq -r '.name')
  EXISTING_CREATED=$(echo "$EXISTING" | jq -r '.created_at // "?"')
  EXISTING_LAST_USED=$(echo "$EXISTING" | jq -r '.last_used_at // empty')

  echo ""
  echo "Você já tem um token ativo '$EXISTING_NAME' nesta conta:"
  echo "  criado em:   $EXISTING_CREATED"
  echo "  último uso:  ${EXISTING_LAST_USED:-nunca usado}"
  echo ""
  echo "O segredo de um token não pode ser recuperado — ele só existe na"
  echo "máquina onde o token foi criado. Para configurar esta máquina,"
  echo "crie um token novo."
  echo ""
  read -rp "[1] Revogar esse token e criar um novo 'opencode'  [2] Criar token adicional 'opencode-2' [2]: " CHOICE < /dev/tty
  echo

  if [ "$CHOICE" = '1' ]; then
    curl -fsS -b "$JAR" -X DELETE "$API_URL/web/me/tokens/$EXISTING_ID" \
      -H "X-CSRF-Token: $CSRF" >/dev/null \
      || { echo "Erro: falha ao revogar o token '$EXISTING_NAME'. Abortando." >&2; exit 1; }
    echo "Token '$EXISTING_NAME' revogado."
    # Lista fresca para calcular o nome do token novo.
    TOKENS=$(curl -fsS -b "$JAR" "$API_URL/web/me/tokens") \
      || { echo "Erro: falha ao re-listar os tokens da conta. Abortando." >&2; exit 1; }
  fi
  # Qualquer resposta diferente de 1 (inclusive Enter) = opção 2: mantém o
  # token existente e cria um token adicional com sufixo.
fi

# Nome do token novo calculado SEMPRE da lista fresca, contando só ATIVOS
# que casam ^opencode(-[0-9]+)?$: 0 ativos → 'opencode'; N ativos →
# 'opencode-$((N+1))'. Assim um 'opencode' revogado não impede recriar o
# nome e nunca há colisão com sufixos já existentes.
OPENCODE_ACTIVE=$(echo "$TOKENS" | jq '[.tokens[] | select(.status=="active" and (.name | test("^opencode(-[0-9]+)?$")))] | length')
if [ "$OPENCODE_ACTIVE" -eq 0 ]; then
  TOKEN_NAME='opencode'
else
  TOKEN_NAME="opencode-$((OPENCODE_ACTIVE + 1))"
fi

echo ""
echo "Criando token '$TOKEN_NAME'..."
CREATE_BODY=$(curl -fsS -b "$JAR" -X POST "$API_URL/web/me/tokens" \
  -H "X-CSRF-Token: $CSRF" \
  -H "Content-Type: application/json" \
  -d "{\"name\":\"$TOKEN_NAME\"}") \
  || { echo "Erro: falha ao criar o token. Abortando." >&2; exit 1; }

API_TOKEN=$(echo "$CREATE_BODY" | jq -r '.token')
if [ -z "$API_TOKEN" ] || [ "$API_TOKEN" = 'null' ]; then
  echo "Erro: resposta de criação de token sem segredo. Abortando." >&2
  exit 1
fi
echo "Token '$TOKEN_NAME' criado."

# -----------------------------------------------------------------------------
# Catálogo de modelos do pool, com o fail-safe do script de atualização:
# só prossegue com um mapa de modelos válido (rejeita a lista OpenAI
# {"object":"list",...} de servidor sem suporte ao format pedido).
# Layout pela versão do OpenCode instalado (major via "opencode --version");
# vazio (binário ausente ou irreconhecível) → V1 por segurança — ADR-0018.
# -----------------------------------------------------------------------------
OC_MAJOR=''
if command -v opencode >/dev/null 2>&1; then
  OC_MAJOR=$(opencode --version 2>/dev/null | sed -nE 's/^[^0-9]*([0-9]+)\..*/\1/p' | head -n 1)
fi

fetch_models() {
  curl -fsS -H "Authorization: Bearer $API_TOKEN" "$API_URL/models?format=$1"
}
valid_models() {
  echo "$1" | jq -e 'type == "object" and .object != "list" and length > 0' >/dev/null
}

LAYOUT='v1'
MODELS=''
MODELS_V1=''
MODELS_V2=''
if [ -n "$OC_MAJOR" ] && [ "$OC_MAJOR" -ge 2 ]; then
  # OpenCode V2 instalado: tenta o formato nativo V2 (ADR-0018). Payload
  # inválido (lista OpenAI/vazia) → avisa e re-busca no formato V1, que o
  # OpenCode V2 normaliza na leitura do config.
  if MODELS=$(fetch_models 'opencode-v2') && valid_models "$MODELS"; then
    LAYOUT='v2'
  else
    echo "Aviso: catálogo V2 indisponível ou inválido no pool; usando o layout V1." >&2
    MODELS=$(fetch_models 'opencode') \
      || { echo "Erro: falha ao consultar o catálogo de modelos. Config NÃO alterado." >&2; exit 1; }
  fi
else
  MODELS=$(fetch_models 'opencode') \
    || { echo "Erro: falha ao consultar o catálogo de modelos. Config NÃO alterado." >&2; exit 1; }
fi

if ! valid_models "$MODELS"; then
  echo "Resposta inesperada do pool (não é um mapa de modelos). Config NÃO alterado." >&2
  exit 1
fi

if [ "$LAYOUT" = 'v2' ]; then
  MODELS_V2="$MODELS"
else
  MODELS_V1="$MODELS"
fi

# -----------------------------------------------------------------------------
# Backup prévio do config (quando existente) — exibido no fim.
# -----------------------------------------------------------------------------
BACKUP_FILE=''
if [ -f "$CONFIG_FILE" ]; then
  BACKUP_FILE="${CONFIG_FILE}.bak-$(date +%Y%m%d-%H%M%S)"
  cp "$CONFIG_FILE" "$BACKUP_FILE"
fi

# -----------------------------------------------------------------------------
# Função: configura o provider 'llm-pool' em um arquivo de config JSON.
# Uso: configure_provider <arquivo> <v1|v2>
# Cria o arquivo se não existir; sobrescreve o provider se já existir.
#   v1: provider/options/npm (legado; OpenCode V2 normaliza na leitura)
#   v2: providers/settings/package (nativo V2 — ADR-0018); remove a entrada
#       V1 legada do mesmo provider para não ficar duplicada.
# -----------------------------------------------------------------------------
configure_provider() {
  local config_file="$1"
  local layout="$2"
  local config_dir
  config_dir=$(dirname "$config_file")
  mkdir -p "$config_dir"

  local models
  if [ "$layout" = 'v2' ]; then
    models="$MODELS_V2"
  else
    models="$MODELS_V1"
  fi

  if [ "$layout" = 'v2' ]; then
    if [ -f "$config_file" ]; then
      echo "Atualizando $config_file (schema OpenCode V2)"
      jq --arg provider_name "llm-pool" \
         --arg base_url "$API_URL" \
         --arg api_key "$API_TOKEN" \
         --argjson models "$models" \
         'del(.provider[$provider_name]) |
          .providers[$provider_name] = {
            "package": "@opencode/ai/providers/openai-compatible",
            "name": $provider_name,
            "settings": { "baseURL": $base_url, "apiKey": $api_key },
            "models": $models
          }' "$config_file" > "$config_file.tmp" && mv "$config_file.tmp" "$config_file"
    else
      echo "Criando $config_file (schema OpenCode V2)"
      jq -n --arg provider_name "llm-pool" \
            --arg base_url "$API_URL" \
            --arg api_key "$API_TOKEN" \
            --argjson models "$models" \
            '{"$schema": "https://opencode.ai/config.json",
              providers: {($provider_name): {
                "package": "@opencode/ai/providers/openai-compatible",
                "name": $provider_name,
                "settings": { "baseURL": $base_url, "apiKey": $api_key },
                "models": $models
              }}}' > "$config_file"
    fi
    return
  fi

  if [ -f "$config_file" ]; then
    echo "Atualizando $config_file"
    jq --arg provider_name "llm-pool" \
       --arg base_url "$API_URL" \
       --arg api_key "$API_TOKEN" \
       --argjson models "$models" \
       '.provider[$provider_name] = {
          "npm": "@ai-sdk/openai-compatible",
          "name": $provider_name,
          "options": { "baseURL": $base_url, "apiKey": $api_key },
          "models": $models
        }' "$config_file" > "$config_file.tmp" && mv "$config_file.tmp" "$config_file"
  else
    echo "Criando $config_file"
    jq -n --arg provider_name "llm-pool" \
          --arg base_url "$API_URL" \
          --arg api_key "$API_TOKEN" \
          --argjson models "$models" \
          '{provider: {($provider_name): {
             "npm": "@ai-sdk/openai-compatible",
             "name": $provider_name,
             "options": { "baseURL": $base_url, "apiKey": $api_key },
             "models": $models
           }}}' > "$config_file"
  fi
}

configure_provider "$CONFIG_FILE" "$LAYOUT"

# Logout best-effort: encerra a sessão no servidor; falha é ignorada — o
# cookie jar temporário é destruído de qualquer forma no EXIT.
curl -fsS -o /dev/null -b "$JAR" -X POST "$POOL_URL/web/logout" \
  -H "X-CSRF-Token: $CSRF" >/dev/null 2>&1 || true

echo ""
echo "OpenCode configurado com o provider 'llm-pool' (layout $LAYOUT) e token '$TOKEN_NAME'."
if [ -n "$BACKUP_FILE" ]; then
  echo "Backup do config anterior salvo em $BACKUP_FILE"
fi
echo ""
echo "Seu token de API: ${API_TOKEN:0:20}..."
echo "Guarde-o em um local seguro. Ele não será exibido novamente."
`
	tmpl, err := texttemplate.New("configure-opencode").Funcs(texttemplate.FuncMap{
		"shellQuote": shellQuote,
	}).Parse(tpl)
	if err != nil {
		return nil, fmt.Errorf("parse configure-opencode script template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute configure-opencode script template: %w", err)
	}
	return buf.Bytes(), nil
}
