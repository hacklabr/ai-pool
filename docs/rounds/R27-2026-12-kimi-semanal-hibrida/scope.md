# R27 — Semanal Kimi em resposta híbrida

## Problema

Depois da R26, chaves Kimi mostram `—` na coluna Semanal quando a API responde 5h/mensal no formato novo e semanal no formato antigo. `parseKimi` só tenta o formato antigo quando nenhum campo novo produz janela.

## Correção

Mesclar janelas novas e legadas por `QuotaWindowKind`: o formato novo prevalece em duplicatas e o legado preenche apenas tipos ausentes. Preservar classificação de erros, no_plan e comportamento de respostas totalmente novas/antigas.

## Fora do escopo

- Mudanças de UI, cotas Z.ai, endpoints ou schema.
- Alteração das regras de desativação/reativação.

## Critérios de aceite

1. Resposta com 5h/mensal novos e `usage` semanal antigo produz as três janelas.
2. Se o mesmo tipo existir nos dois formatos, o novo prevalece sem duplicação.
3. Respostas totalmente novas/antigas mantêm resultados e ordem atuais.
4. Payload vazio/no_plan e erros continuam classificados como antes.
5. Teste de regressão falha sem a correção; testes e CI passam.
6. Publicação como v0.22.1 autorizada pelo Rafael.
