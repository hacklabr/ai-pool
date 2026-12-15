# Deviations of round R18 — Requisições simultâneas

## Deviation 1 — Release após a filha #66, antes da fila de espera (#67)
- **Planned:** ordem `#66 → #67` em sequência e `#68` em paralelo, com um único
  fechamento de rodada ao final (`scope.md`, "Estrutura de execução").
- **Implemented:** `#66` sozinha e urgente, `#68` em paralelo (independente,
  não trava a entrega); **release intermediária** (`CHANGELOG` 0.15.0 + tag
  `v0.15.0`, deploy em produção) logo após a #66 chegar à `main`; `#67` só
  retoma depois da release em produção. Ordem que vale: #66 e #68 agora →
  release 0.15.0 → #67.
- **Reason:** "hoje tem sido um problema muito sério o bloqueio das chaves. então
  eu quero priorizar e já entregar uma versão corrigindo isso antes de continuar
  na fila de espera." — @rafaelchavesfreitas, 2026-12-15, no portão de
  consentimento da onda; "preciso publicar com urgência" (consentimento).
- **Decision registered at:** https://github.com/hacklabr/ai-pool/issues/65#issuecomment-7734829851
  (avaliação de viabilidade do épico, 2026-12-15) e sessão de execução em modo
  direto da mesma data.
- **Reference document updated:** `docs/rounds/R18-2026-12-requisicoes-simultaneas/scope.md`
  ("Estrutura de execução" — a tabela original é o plano; este desvio é o que
  vale na execução) e `CHANGELOG.md` (`[0.15.0]`, no commit da release).

## Deviation 2 — #66: `usage_logs.error_class` não é observável para recusa de concorrência
- **Planned:** "a recusa aparece como `rate_limit` em `usage_logs.error_class`"
  (RF-20; critério de aceite da #66; desenho §4.2 assumia que "o resto do
  caminho de registro não muda").
- **Implemented:** `ClassifyErrorClass` devolve `rate_limit` para concorrência
  (unit-testado), mas tentativas recusadas pelo provedor **não geram linha** em
  `usage_logs`: o proxy só registra a resposta entregue e, ao esgotar o chain,
  grava apenas 502 + `requests_total` (`server.go:337-343`; invariante da #43
  "uma requisição, um registro"). A recusa é visível pela auditoria de borda
  `provider_key.cooldown` (`limit_layer: concurrency`), pela métrica
  `aipp_key_concurrency_refusals_total{provider}` e pelo log estruturado.
- **Reason:** descoberta na implementação — o caminho de dados assumido não
  existe para tentativas recusadas; registrar cada tentativa recusada mudaria a
  invariante da #43 e os dashboards/calibração — decisão de produto que não
  cabe na correção urgente. Candidato a issue própria (Minimal) após a release.
- **Decision registered at:** https://github.com/hacklabr/ai-pool/issues/66
  (comentário de aceitação de 2026-12-15, com o veredito "parcialmente atendido"
  nesse critério).
- **Reference document updated:** `docs/reference/prd.md` RF-20 (redação da
  classe do erro e da visibilidade), `scope.md` RF-20 e `design.md` §4.2 (nota),
  todos no ramo `docs/r18-requisicoes-simultaneas`; `CHANGELOG.md` da #66
  (emenda `docs(changelog): esclarece a visibilidade da recusa de concorrência`).
