# R29 — Popover de renovação das cotas

## Problema

As colunas mostram a data apenas quando a cota está esgotada. Para percentuais como 97%, o administrador não consegue consultar a renovação sem outra fonte.

## Decisão aprovada

Toda célula com percentual e `ResetAt` oferece um popover com o nome da janela, data/hora absoluta e tempo relativo até a renovação. Abertura por hover e foco; toque no celular pode focar o percentual. Associação acessível com `aria-describedby`/tooltip e IDs únicos por chave/janela.

Cotas esgotadas mantêm a data inline abaixo de 100% e também podem oferecer o popover. Sem data, não há popover nem controle extra. Atualizações OOB substituem percentual e popover juntos.

## Fora do escopo

- Novos endpoints, dependências JS ou mudanças de regras de negócio.
- Alteração das colunas, cores ou comportamento de refresh/gift.
- Merge/release sem solicitação posterior.

## Critérios de aceite

1. Hover sobre percentual com ResetAt mostra janela, data absoluta e tempo relativo.
2. Foco por teclado mostra o mesmo conteúdo e possui indicador visível; Escape não deixa estado preso.
3. Toque/foco móvel permite consultar sem hover e sem overflow.
4. Popover não é cortado pela tabela e permanece legível nos temas claro/escuro.
5. Sem ResetAt, nenhum popover vazio aparece; 100% mantém data inline.
6. IDs e aria-describedby permanecem únicos após OOB/refresh/gift.
7. Testes de template e interações no browser passam, além do CI local.
