# R28 — Contadores zerados da Kimi

## Problema

A API Kimi pode devolver `usages.limit_5h.used_ratio` ou `limit_7d.used_ratio` zerados enquanto os contadores legados da mesma janela mostram consumo real. A precedência atual do formato novo faz a tela exibir 0% incorretamente. Evidência pública: MoonshotAI/kimi-code#3908.

## Correção aprovada

Reconciliar os formatos por tipo e identidade temporal da janela:

- novo zerado + legado positivo + resets equivalentes → legado prevalece;
- resets divergentes → novo permanece, evitando misturar janelas;
- ausência de semanal nova + placeholder legado zerado → semanal ausente em plano novo;
- zero com evidência de janela válida continua sendo 0%;
- formatos puramente novos/antigos e classificação de erros/no_plan preservados.

## Fora do escopo

- Mudanças de UI, endpoints, schema, outros provedores ou regras de roteamento.

## Critérios de aceite

1. 5h novo zerado + legado positivo com mesmo reset mostra o valor legado.
2. Semanal nova zerada + `usage` positivo com mesmo reset mostra o valor legado.
3. Reset divergente mantém o valor novo.
4. Plano novo sem `limit_7d` e com legado semanal zerado não ganha coluna semanal com 0%.
5. Zero real com janela semanal válida permanece 0%.
6. A mesclagem de ausências da R27 e os formatos puros continuam cobertos.
7. Regressões falham sem a correção; testes e CI passam.
8. Publicação como v0.22.2 autorizada pelo Rafael.
