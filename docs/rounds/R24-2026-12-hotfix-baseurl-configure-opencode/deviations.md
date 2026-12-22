# Deviations of round R24 — Hotfix: baseURL sem `/api` no configure-opencode.sh

## Deviation 1 — Asserção de login na raiz sem chaves (`$POOL_URL` vs `${POOL_URL}`)
- **Planned:** a delegação pedia a asserção de login na raiz como
  `"${POOL_URL}/web/login"` (com chaves).
- **Implemented:** asserção usa a forma literal do script,
  `"$POOL_URL/web/login"` (sem chaves); login/logout no template ficaram
  intocados.
- **Reason:** trocar o template para `${POOL_URL}` no login seria mudança
  cosmética fora do escopo do fix ("NÃO mude login/logout"); a intenção da
  asserção (login na raiz + asserção negativa contra `$API_URL/web/login`)
  está integralmente coberta.
- **Decision registered at:** reconciliação de 2026-12-22 — **aceito**
  (registrada na issue [#87](https://github.com/hacklabr/ai-pool/issues/87)).
- **Reference document updated:** `internal/adapters/httpserver/admin/configure_opencode_test.go`
  (`TestRenderConfigureOpencodeScript_BaseURLAPI`) e `docs/reference/prd.md`
  RF-23 (baseURL `<pool>/api`, divisão raiz `/web/*` vs `/api/*`).
