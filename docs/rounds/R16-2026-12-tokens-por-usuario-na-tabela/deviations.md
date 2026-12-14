# Deviations of round R16 — Tokens 24h/7d/30d na tabela de usuários, com ordenação
<!-- Toda divergência entre o planejado e o implementado. Desvio não declarado
     é o embrião de documentação contraditória. -->

## Deviation 1 — Número da rodada: R15 planejado → R16 implementado
- **Planned:** R15 (pasta `docs/rounds/R15-2026-12-tokens-por-usuario-na-tabela`, número anunciado na triagem).
- **Implemented:** R16 (pasta `docs/rounds/R16-2026-12-tokens-por-usuario-na-tabela`).
- **Reason:** a main recebeu a rodada R15 de #44 (PR #57) enquanto esta rodada estava em execução; pela regra do fluxo, em colisão de rodadas paralelas a mais recente é renumerada e re-anunciada. Decisão por regra, executada pelo facilitador e re-anunciada ao humano na sessão.
- **Decision registered at:** issue #59 (comentário de renumeração) e PR #61.
- **Reference document updated:** `docs/rounds/R16-2026-12-tokens-por-usuario-na-tabela/scope.md` (seção Decisões) — commit de renumeração, PR #61.

## Deviation 2 — Número do requisito: RF-14 planejado → RF-19 implementado
- **Planned:** RF-14.
- **Implemented:** RF-19.
- **Reason:** colisão de numeração com o RF-14 da rodada R12 (cota real), que entrou na `main` antes da R16 ser enviada; pela regra de IDs contínuos renumera-se a rodada mais recente.
- **Decision registered at:** issue #59.
- **Reference document updated:** `docs/reference/prd.md` (RF-19).
