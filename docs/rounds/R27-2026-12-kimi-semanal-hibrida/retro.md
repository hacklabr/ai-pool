# Retrospective — R27

## What worked

- O print de produção direcionou a investigação ao view-model e depois ao parser da Kimi.
- A causa ficou delimitada ao fallback condicional que ignorava o formato antigo quando qualquer janela nova existia.
- A correção mescla por tipo sem alterar respostas puras, UI, endpoints ou regras de roteamento.
- Testes híbridos cobrem a semanal recuperada e a precedência do formato novo em duplicatas.

## Signals

- Regressão funcional detectada após a R26; testes anteriores não cobriam resposta parcialmente nova com semanal legada.
- Nenhum desvio de escopo ou ADR novo.

## Residual limitations

- A correção usa fixtures derivadas das respostas conhecidas; nenhuma credencial real foi acessada durante os testes.
