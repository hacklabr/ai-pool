# R26 — Colunas de cota por janela

## Problema

A coluna única de cota introduzida na R25 ainda exige leitura de vários detalhes para comparar o consumo. O administrador quer enxergar imediatamente 5h, semanal e mensal, sem a janela MCP Tools e sem botões soltos dentro das cotas.

## Decisão aprovada

A tabela terá colunas próprias para **5h**, **Semanal** e **Mensal**. Cada célula apresenta somente o percentual utilizado, com quatro faixas visuais calculadas sobre o percentual arredondado:

- verde: abaixo de 70%;
- amarelo: 70% até menos de 85%;
- laranja: 85% até menos de 95%;
- vermelho: 95% ou mais.

Quando a utilização arredondada chegar a 100%, a data de renovação aparece abaixo do percentual vermelho. Na ausência de percentual, a célula mostra um traço e mantém o motivo acessível; erros nunca viram 0%.

A janela **MCP Tools** não é renderizada. A ação individual **Ler cota novamente** e os resets bancados disponíveis da Z.ai passam para o menu **Ações**. Reset bancado continua identificado por janela, com expiração e guarda de janela fresca; o consumo relê todas as colunas e o retorno da chave. O botão global **Atualizar cotas** permanece.

## Restrições

- Uma leitura inicial por chave, sem multiplicar chamadas ao provedor por coluna.
- Manter endpoints existentes, RBAC, CSRF, confirmações, auditoria e reativação pós-gift.
- Preservar o filtro de indisponíveis e sua sincronização OOB.
- Atualizar colunas, menu e retorno sem recarregar a página após refresh/gift.
- Validar desktop, celular e temas claro/escuro.

## Fora do escopo

- Novas janelas ou provedores.
- Alterar leitura/cálculo de cotas, thresholds de roteamento ou regras de desativação.
- Novos endpoints ou mudanças de schema.
- Redesenhar outras páginas.

## Critérios de aceite

1. A tabela mostra colunas 5h, Semanal e Mensal, cada uma com percentual grande e sem barra/detalhes concorrentes.
2. As cores respeitam verde <70, amarelo 70–84.9, laranja 85–94.9 e vermelho ≥95, inclusive nos limites arredondados.
3. Cota esgotada mostra 100% em vermelho e a data de renovação abaixo; ausência de percentual nunca aparece como 0%.
4. MCP Tools não aparece no HTML da tabela ou dos fragmentos.
5. Ler cota novamente está no menu Ações e atualiza as três colunas e o retorno; Atualizar cotas continua funcionando.
6. Reset bancado 5h/semanal aparece somente quando disponível, com expiração/guarda, e seu consumo atualiza cota, menu e retorno sem reload.
7. Desktop, celular e temas claro/escuro não apresentam overflow ou sobreposição.
8. Testes focados, CI e validação renderizada passam.

## Entrega autorizada

O Rafael autorizou em 2026-12-23 execução completa sem novas confirmações até merge e push da próxima tag.
