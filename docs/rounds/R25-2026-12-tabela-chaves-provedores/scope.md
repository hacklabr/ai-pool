# R25 — Tabela de chaves de provedores

## Problema

A página `/web/admin/keys` apresenta cada chave como um cartão alto, com alertas e ações competindo por atenção. A delimitação, a comparação de cotas e a localização das operações ficam difíceis, sobretudo quando muitas chaves estão sem plano ativo.

## Usuário e contexto

Administradores que acompanham a saúde do pool e precisam testar, editar, desativar ou reativar chaves.

## Decisão de escopo

Substituir os cartões por uma tabela compacta, com identificação, estado, uso, cotas e retorno alinhados. Reunir as operações de cada chave em um menu “Ações”, sem alterar endpoints, permissões, confirmações ou regras de negócio.

A visualização inicial omite somente chaves `manual_disabled` e chaves `auto_disabled` cuja última leitura identifica `no_plan`. Um controle “Mostrar indisponíveis (N)” revela essas linhas sem recarregar a página. Chaves automaticamente desativadas por cota, autenticação ou outros motivos permanecem visíveis porque representam pendências operacionais ou retorno potencial. Nenhum registro é excluído ou arquivado.

## Medida de sucesso

O administrador consegue identificar chaves úteis, comparar suas cotas e localizar ações sem atravessar grandes áreas vazias ou blocos de alerta. As indisponíveis podem ser reveladas com um clique.

## Requisitos alterados

- **RF-05 — Painel admin:** a listagem de chaves passa a usar tabela compacta, menu de ações e visualização padrão sem indisponíveis, com controle para revelá-las.
- **RF-14 — Leitura da cota real por chave:** o fragmento de cota passa a ocupar a célula de cada linha; conteúdo, carregamento HTMX, erros, medidores, gift reset e atualização fora de banda do retorno são preservados.

Nenhum RF/RNF novo. Nenhuma jornada nova.

## Restrições

- Preservar endpoints, HTMX, Alpine, RBAC, CSRF e confirmações administrativas.
- Manter todas as ações atuais e seus estados de exibição.
- Manter cotas e retorno atualizáveis por HTMX, inclusive fora de banda.
- Validar desktop, celular e temas claro/escuro.
- Não expor segredos nem alterar roteamento, desativação ou cotas.

## Fora do escopo

- Excluir ou arquivar chaves.
- Novos filtros além da revelação de indisponíveis.
- Novos endpoints, mudanças de schema ou regras de negócio.
- Redesenhar outras páginas administrativas.
- Fazer deploy em produção.

## Critérios de aceite

1. A listagem usa tabela compacta e alinhada, sem textos gigantes, grandes vazios ou delimitação ambígua.
2. Cada linha comunica identidade, estado e pendência principal antes dos detalhes secundários.
3. As cotas ficam legíveis e comparáveis, inclusive durante carregamento e erro.
4. Um menu “Ações” reúne as operações da chave; todas continuam funcionando e as destrutivas mantêm confirmação.
5. Chaves `manual_disabled` e `auto_disabled` por `no_plan` ficam ocultas por padrão e podem ser reveladas por controle explícito com contagem; demais chaves continuam visíveis.
6. A página funciona em desktop e celular, nos temas claro e escuro, sem overflow ou sobreposição.
7. Testes relevantes e verificações do projeto passam; o resultado renderizado é conferido no navegador.
