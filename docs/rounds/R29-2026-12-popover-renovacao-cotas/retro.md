# Retrospective — R29

## What worked

- O popover reutiliza o ResetAt já presente no view-model, sem endpoint ou JavaScript novo.
- A mesma célula carrega percentual, tooltip e data inline, mantendo tudo sincronizado nas trocas OOB.
- Hover, foco por teclado e toque foram verificados no browser, em claro/escuro e desktop/mobile.
- As primeiras capturas móveis evidenciaram a necessidade de aguardar a transição e conferir opacidade/empilhamento antes do aceite visual.

## Signals

- Nenhum desvio de escopo ou ADR novo.
- Merge e release ficaram explicitamente fora desta autorização.

## Residual limitations

- A validação visual usa renderer e HTMX reais com fixtures, sem backend/provedores ativos.
