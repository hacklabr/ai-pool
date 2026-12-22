# Retro of round R24 — Hotfix: baseURL sem `/api` no configure-opencode.sh

> Reconciliação de 2026-12-22 (modo direto, Minimal, issue única #87).
> Regressão da R20/#79 (v0.18.0) detectada pelo humano em uso real.

## Sinais da rodada
- **Lacunas de especificação:** 1, resolvida em correção — o RF-23 não
  explicitava o valor do `baseURL` gravado; agora explicita
  (`<pool>/api`, divisão raiz `/web/*` vs `/api/*`).
- **Novos requisitos descobertos na etapa 3:** 0.
- **Inviabilidades tardias:** 0. **Doc-bugs:** 0. **Overrides:** 0.

## Aprendizados de processo
1. **O teste de conteúdo não pegou a regressão porque não pinçava o valor
   gravado:** as asserções da R20 checavam caminhos de chamada
   (`$POOL_URL/api/...` literais), mas nenhuma asserção cobria o argumento
   `--arg base_url` — exatamente o ponto que divergiu do convite. Hotfix
   adiciona asserção positiva + negativa nesse ponto; lição: em scripts
   "espelho de outro script", asserção deve cobrir **cada lugar onde os dois
   scripts devem diferir OU coincidir** explicitamente.
2. **Fidelidade byte-a-byte tem exceção silenciosa:** o `configure_provider`
   foi copiado fiel do convite, mas o *contexto* da variável interpolada
   mudou (convite: `PoolURL` já contém `/api`; nosso handler: base crua).
   Fidelidade de bloco ≠ fidelidade de contrato. Ao copiar código entre
   scripts, listar explicitamente as variáveis de fronteira e seus valores.
3. **Verificação empírica do teste:** o especialista revertiu o fix e confirmou
   que o teste novo falha antes de restaurar — padrão barato (1 comando) que
   separa "asserção pinça o comportamento" de "asserção décorativa".
