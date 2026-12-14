# Scope of round R12 — Cota real dos planos

## Variant
condensed — executado em modo direto (uma sessão) por decisão do humano;
registro de override nos comentários do épico #38.

## Contexto

O pool não enxerga a cota real das chaves dos planos Z.ai GLM Coding Plan e
Kimi Code. A rodada R02 (épico #17) registrou que nenhum dos dois provedores
expõe API de cota; o openchamber mostra o contrário. Esta rodada usa a API de
uso dos dois provedores — autenticada pela própria chave do plano — em quatro
pontos: painel, data de desbloqueio, escolha de chave para sessões novas e
desativação antecipada.

## Requirements introduced
<!-- Novos RFs/RNFs criados nesta rodada. Entram no PRD vivo na implementação. -->
- RF-14 — **Leitura da cota real por chave.** O pool consulta a API de uso do
  provedor com a própria chave, por chave, e o painel de chaves mostra a cota
  real: janelas (5h, semanal, mensal e as demais que o provedor informar),
  % usado, horário da renovação e nome do plano, com o horário da leitura.
  Falhas são classificadas e exibidas (provedor sem leitura suportada,
  autenticação recusada, erro do provedor, resposta não reconhecida,
  rede/timeout) — nunca como 0%. A última leitura de cada chave fica em
  memória, com prazo de validade configurável. (#39)
- RF-15 — **Data de desbloqueio pela leitura.** Em toda desativação por cota
  (auto-desativação e teste de chaves com 429), a data de desbloqueio passa a
  vir da renovação real da janela esgotada, lida fora do caminho do request.
  A leitura vence o texto do erro, que vence a espera progressiva. Várias
  janelas esgotadas → vale a renovação mais tardia. Data no passado ou acima
  do teto é ignorada. Falha na leitura = comportamento anterior. A auditoria
  da transição registra a fonte da data. (#40)
- RF-16 — **Escolha de chave pela folga em sessão nova.** Sessão existente
  continua na mesma chave (afinidade intacta). Sessão nova: entre as chaves
  utilizáveis do provedor, exclui as que constam com janela estourada (ou
  acima do percentual configurado) e escolhe a de maior folga; empate ou
  ausência de leitura fresca → menos usada recentemente (critério atual). Se
  todas constarem estouradas, o filtro é ignorado. Nenhuma chamada de rede ou
  banco entra no caminho da escolha. (#41)
- RF-17 — **Desativação antecipada.** Tarefa periódica in-process lê a cota
  das chaves de provedores com leitura suportada (intervalo, timeout e
  concorrência configuráveis) e alimenta a última leitura em memória. Janela
  estourada em chave ativa → desativação (`quota_exceeded`) com a renovação
  real como data de desbloqueio; chave desativada por cota cuja janela já
  renovou → data corrigida. Leitura recusada ou falha → nenhum estado de
  chave muda. (#42)
- RF-18 — **Chave sem plano de código ativo permanece inativa.** Quando a API
  de uso diz que a conta não tem plano de código (`no_plan`, classe própria de
  erro da leitura), a chave sai do pool **sem retorno agendado**
  (`auto_disabled` + `disabled_until` NULL): nem o agendador de reativação nem
  a reativação lazy a devolvem. A desativação automática exige **duas leituras
  consecutivas** (contagem em memória) e tem interruptor próprio
  (`AIPP_QUOTA_NO_PLAN_DISABLE`, default ligado). Reativação manual é recusada
  (409), teste de chave que ativaria (200) mantém a chave desativada e o
  cadastro registra a chave já desativada — os três só barram no `no_plan` de
  leitura nova; qualquer outra falha segue como hoje. O plano voltando, a mesma
  leitura periódica devolve a chave (ou vira `quota_exceeded` com a renovação
  real, se a janela já estiver esgotada). Requer migration para aceitar o motivo
  `no_plan` no CHECK de `disabled_reason`. (#60)
- RF-14 — **polimento do painel (#60):** o bloco "cota no provedor" ganha
  barras de medição com faixas de cor (normal < 70%, atenção ≥ 70%, crítica ≥
  95%, selo "esgotada" a partir de 100%), percentual arredondado a uma casa,
  data de retorno da chave em destaque no cabeçalho do cartão, motivo de
  desativação em PT-BR, botão "Atualizar cotas" (todas, sem testar conexões) e
  "Testar todas" que faz a página voltar com a cota relida; o caso "sem plano"
  tem texto próprio ("sem plano de código ativo no provedor") e tom de erro.

## Requirements changed
<!-- RFs/RNFs existentes modificados nesta rodada, com o resumo da mudança. -->
- RF-03 — **before:** a data de desbloqueio vem do parse da mensagem de erro
  do provedor ou, sem data, da espera progressiva; a chave só sai do pool
  após o limiar de erros. **now:** em provedores com leitura de cota, a data
  vem da renovação real informada pelo provedor (RF-15), com o parse e a
  espera como plano B; e a chave pode sair do pool antes do primeiro erro
  (RF-17) — inclusive **sem retorno agendado**, quando a conta não tem plano
  de código (`no_plan`, RF-18), caso em que nem o agendador nem a reativação
  lazy a devolvem.
- RF-05 — **before:** a tela de chaves mostra os estados visuais, o teste de
  chaves e o uso do plano estimado. **now:** passa a mostrar também o bloco
  "cota no provedor" por chave, carregado sob demanda (RF-14, polido na #60).
- RF-01 — **before:** roteamento por afinidade de cache de contexto e, sem
  afinidade, LRU entre as chaves habilitadas. **now:** sessão nova escolhe
  pela folga com o LRU como desempate e plano B; a afinidade não muda (RF-16).

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Provedores além dos planos Z.ai/GLM Coding e Kimi Code.
- "Gift reset" da Z.ai (é uma escrita na conta do provedor).
- Saldo pay-as-you-go (Kimi Open Platform / `api.moonshot.*`, Z.ai
  pay-as-you-go).
- Retirar a estimativa local de uso do plano (RFs das rodadas R02–R04): ela
  continua, inclusive para provedores sem leitura.
- Histórico persistido de leituras; alertas e notificações.
- Mudar o limiar de auto-desativação (5 erros em 2 min) ou a espera
  progressiva.
- Variantes de host sem chave no pool (Zhipu CN `open.bigmodel.cn`, Kimi
  global `api.kimi.ai`): só se a validação ao vivo recomendar.

## Estrutura de execução

| Issue | Entrega | Depende de | Paralelismo |
|---|---|---|---|
| #39 | Fundação: leitura e painel (RF-14) | — | núcleo sozinho; leitores por provedor em paralelo na onda 2 |
| #40 | Data de desbloqueio pela leitura (RF-15) | #39 | onda 2, em paralelo com #41 e #42 |
| #41 | Escolher chave pela folga (RF-16) | #39 | onda 2, em paralelo com #40 e #42 |
| #42 | Desativar antes de errar (RF-17) | #39 | onda 2, em paralelo com #40 e #41 |
| #60 | Polimento do painel (RF-14) e regra sem plano (RF-18) | #39–#42 | onda 3, após o teste real; PR #62 |

Cobertura requisito × issue: RF-14 → #39 · RF-15 → #40 · RF-16 → #41 ·
RF-17 → #42 · RF-18 → #60. A revisão final da rodada (reconciliação) é conduzida pelo
facilitador na mesma sessão, ao fechamento do épico #38.
