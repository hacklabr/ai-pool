# Scope of round R24 — Hotfix: baseURL sem `/api` no configure-opencode.sh

## Variant
minimal — hotfix pós-release (v0.19.1), executado em modo direto por decisão
do humano; issue única #87 (born from free text — relato do humano em
2026-12-22). Regressão introduzida pela R20 (#79, entregue em v0.18.0).

## Contexto

O script `GET /setup/configure-opencode.sh` grava o provider `llm-pool` no
`opencode.json` com `baseURL` **sem** o sufixo `/api`
(`https://llm-pool.hacklab.com.br` em vez de `https://llm-pool.hacklab.com.br/api`) —
o OpenCode chama `/chat/completions` na raiz (404) e o provider fica
inacessível. O próprio script funciona porque suas chamadas usam caminhos
literais (`$POOL_URL/web/login` na raiz; `$POOL_URL/api/...` com `/api` no
path) — só o valor **gravado** no config sai errado. Efeito colateral: o
`update-models.sh` também falha sobre esse config (lê o `baseURL` dele) até o
config ser reescrito. Causa raiz: `invite.go` interpola `PoolURL =
publicURL + "/api"` (mesmo valor para chamadas e para o config); o
`configure_opencode.go` recebeu a base **sem** `/api` e o `configure_provider`
usa `--arg base_url "$POOL_URL"` nas 4 ocorrências (V1/V2 × criar/atualizar).

## Requirements changed

- **RF-23 — precision fix:** o provider gravado passa a ter explicitamente
  `baseURL = <pool>/api` (mesmo valor que o convite escreve), via variável
  `API_URL="${POOL_URL}/api"` no script — usada nas chamadas `/api/*` (tokens,
  models) e como `--arg base_url` do `configure_provider`; login/logout
  permanecem na raiz (`$POOL_URL/web/login`, `$POOL_URL/web/logout` — sem
  `/api`, como roteia o `composeHandler`). **Before:** `baseURL` gravado era a
  base crua. **Now:** base + `/api`.

## Requirements introduced / discontinued

- (nenhum)

## Out of scope for this round

- Correção automática de configs já quebrados pela v0.18.0 (a re-execução do
  script corrigido sobrescreve o provider inteiro — instrução no CHANGELOG).
- Mudanças nos demais scripts (`invite`, `update-models`) — sem regressão
  neles.

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #87 | `API_URL` no template + asserções de regressão + docs + v0.19.1 | exclusivo; worktree `issue-87` |

## Critérios de aceite (observáveis, verificáveis por terceiro)

1. Script grava `"baseURL": "<pool>/api"` nos 4 blocos jq (V1/V2 ×
   criar/atualizar) — asserção de teste que **falha sem a correção**.
2. Login/logout permanecem na raiz (`$POOL_URL/web/...` — asserção); tokens
   e models via `$API_URL` (`/api/...` — asserção).
3. `bash -n`, handler público 200 e suíte completa com race OK; `make
   ci-local` verde.
4. Docs sem contradição (RF-23 explicita o `baseURL = <pool>/api`; README
   idem na subseção "Já tem conta?"); CHANGELOG `### Fixed` na v0.19.1 com
   instrução de re-execução para quem rodou a v0.18.0.
