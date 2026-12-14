# Deviations of round R15 — Gráficos de uso do admin

<!-- Toda divergência entre o planejado e o implementado. Desvio não declarado
     é o embrião de documentação contraditória. -->

## Deviation 1 — Numeração da rodada: R14 → R15
- **Planned:** rodada R14 (metadata da #44 registrada na triagem, 2026-12-14).
- **Implemented:** R15 (`docs/rounds/R15-2026-12-graficos-uso-admin/`, metadata `Round: R15` na #44).
- **Reason:** colisão de numeração — a #45 foi criada em paralelo (outra sessão) e reivindicou R14 entre a triagem e o nascimento da pasta; pela regra de IDs contínuos, a rodada mais recente renumera. Não é decisão de escopo.
- **Decision registered at:** sessão de 2026-12-14 (renumeração anunciada no chat); issue #44.
- **Reference document updated:** `docs/rounds/R15-2026-12-graficos-uso-admin/scope.md` (título); metadata `Round: R15` na #44.

## Deviation 2 — B: formato do array horário (plano → linhas)
- **Planned:** substituir `{{$h.BucketHour.Unix}}000` por `{{$h.BucketHour.UnixMilli}}` em `user_detail.html`, mantendo o formato do array embutido.
- **Implemented:** `UnixMilli` e o array passou de plano (`[ms, req, tok, cache, ms, …]`) para linhas (`[[ms, req, tok, cache], …]`), que é o formato que o JS da página consome (`r[0]`, `r[1]`, `r[2]`).
- **Reason:** descoberta durante a execução — o JS iterava linhas desde o commit inicial, mas o array era plano; o erro de sintaxe mascarava o desencontro. Só com o JSON válido o gráfico continuaria vazio.
- **Decision registered at:** issue #44 — relatório do especialista de implementação registrado na sessão de 2026-12-14 e aceite no comentário "Aceite — veredito por critério" (verificação no Chrome em `/web/admin/users/19`, gráfico com 2 buckets).
- **Reference document updated:** `web/templates/pages/user_detail.html` (comentário no template); teste `internal/adapters/httpserver/admin/templates_render_test.go` (`TestRenderUserDetail_HourlyJSONIsValid`). PRD não muda (comportamento restaurado).

## Deviation 3 — A: feedback visual do `errors` no painel
- **Planned:** sinalizar a dimensão que falhar apenas no payload JSON (`errors.<dim>`).
- **Implemented:** além do payload, o JS de `usage_stats.html` consome `data.errors[dim]` e exibe "Não foi possível carregar." no cartão do gráfico afetado; teste unitário do envelope JSON.
- **Reason:** sem consumo na interface o sinal ficaria invisível para o admin — o objetivo do item era não falhar em silêncio.
- **Decision registered at:** issue #44 — relatório do especialista registrado na sessão de 2026-12-14 e aceite no comentário "Aceite — veredito por critério" (https://github.com/hacklabr/ai-pool/issues/44).
- **Reference document updated:** comentário em `internal/adapters/httpserver/admin/usage_stats.go`; teste `usage_stats_response_test.go`. PRD não muda.

## Deviation 4 — Gate local `gosec` cego neste toolchain
- **Planned:** `make ci-local` completo localmente como evidência (vet, race tests, gofmt, govulncheck, gosec).
- **Implemented:** vet, race tests, gofmt e govulncheck pelo `make ci-local`; `gosec` rodado com binário atualizado (`go install …@latest` em GOBIN temporário, o mesmo que o CI instala), que acusou 2 G115 no código novo — corrigidos antes do PR (`fix(admin): fmtMTokens sem conversões int↔uint`); o `gosec` do PATH (v2.27.1) pula todos os pacotes neste toolchain (`go1.27.4-X:nodwarf5`, "export data version 5") e falha de forma idêntica na `main` — não é regressão da branch.
- **Reason:** ambiente de desenvolvimento (binário gosec desatualizado × toolchain local), não decisão de escopo.
- **Decision registered at:** issue #44 — comentário "Aceite — veredito por critério" (https://github.com/hacklabr/ai-pool/issues/44), sessão de 2026-12-14.
- **Reference document updated:** `docs/rounds/R15-2026-12-graficos-uso-admin/retro.md` (sinal de processo "Gate local cego").

<!-- Desvios posteriores são declarados aqui no ato, com a tripla factual
     (planejado → implementado → motivo), link da decisão e documento de
     referência atualizado. -->
