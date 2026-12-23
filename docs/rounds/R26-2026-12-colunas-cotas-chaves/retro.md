# Retrospective — R26

## What worked

- O feedback visual foi convertido em colunas fixas e percentuais sem detalhes concorrentes.
- Um loader permanente e respostas OOB preservaram uma única leitura inicial por chave.
- Refresh individual/global, gift reset, retorno e indisponibilidade foram exercitados com renderer e HTMX reais.
- A validação no browser encontrou e corrigiu o compartilhamento de fila do HTMX no refresh global usando `source` explícito.
- Screenshots desktop/mobile e claro/escuro confirmaram a densidade e a ausência de overflow.

## Signals

- Nenhuma expansão de escopo, override ou decisão duradoura nova.
- Nenhum endpoint, schema ou regra de negócio alterado.
- Nenhum desvio entre scope e implementação.

## Residual limitations

- A validação visual usou fixture e endpoints temporários, sem PostgreSQL ou provedores reais.
- Os testes Go existentes cobrem os contratos dos endpoints, CSRF/RBAC, auditoria e reativação.
