# Scope of round R15 — Gráficos de uso do admin

## Variant
minimal (modo direto — sessão única de 2026-12-14)

## Contexto
Briefing aprovado no chat em 2026-12-14; registro no corpo e no comentário de desenho técnico da issue #44. Reprodução com o dump de produção restaurado (`docker compose`, DEV_MODE; schema `202609281000`, 490.916 linhas em `usage_logs`). Três gráficos de uso do admin não renderizam com dados reais (causas independentes) e os valores de tokens são ilegíveis na casa dos bilhões.

## Requirements introduced
- Nenhum requisito novo. (A exibição de tokens em milhões é convenção acrescentada ao RF-07 — ver "changed".)

## Requirements changed
- RF-07 — Registro de uso e dashboard | antes: KPIs e gráficos de tokens exibidos como inteiros com separador de milhar | agora: valores de tokens exibidos em milhões ("MTokens") em KPIs, tabelas e eixos do Dashboard, do Painel de Estatísticas, do detalhe do usuário e do "Meu uso", com o valor exato no `title`/tooltip; requisições, erros e latência continuam inteiros.

## Requirements discontinued
- Nenhum.

## Bugs restaurados (comportamento especificado; PRD não muda)
- A — Painel de Estatísticas, "Por modelo": `GROUP BY 0` inválido no PostgreSQL (#44).
- B — Detalhe do usuário, gráfico horário: JSON embutido inválido no template (#44).
- C — Dashboard, 3 gráficos: `x-init` referencia `$wire` do Livewire (#44).

## Out of scope for this round
- Rollups de uso inflados (~50×) pelo job re-agregar a cada minuto com upsert aditivo — #47.
- `KeyRepo.TouchLastUsedBatch` falhando a cada tick — #48.
- Buckets "dia" em UTC exibidos como 21:00 no fuso local — #49.
- Logger no pacote `admin` (injeção via `main.go`).
- Cartão "Atividade recente" do Dashboard (placeholder).
- Painel de Chaves (`keys.html`); novos filtros, métricas ou redesenho; automação de partições (#6).
