# Retrospective — R25

## What worked

- A direção visual foi corrigida cedo: a preferência por tabela e menu de ações substituiu a proposta inicial de cartões antes da implementação.
- O view-model existente já expunha o desfecho `no_plan`, evitando endpoint, consulta e estado persistido novos.
- A revisão independente encontrou a dessincronização entre OOB e o filtro antes do PR; a correção foi validada com HTMX real na entrada e saída de `no_plan`.
- Screenshots em desktop, celular e temas claro/escuro tornaram a revisão visual concreta.

## Signals

- Nenhuma reclassificação, override ou expansão de escopo.
- Nenhuma decisão técnica duradoura nova; nenhum ADR necessário.
- Nenhum desvio entre o briefing aprovado e a implementação.

## Residual limitations

- A validação visual usou HTML real do renderer embed, partials e assets do projeto em fixture estática; as mutações não foram exercitadas contra um backend administrativo ativo.
- O viewport de 320 px não recebeu validação plena; o comportamento móvel foi conferido em 390 px.
- Leitores de tela não foram exercitados; a presença dos cabeçalhos na árvore de acessibilidade móvel foi verificada no navegador.
