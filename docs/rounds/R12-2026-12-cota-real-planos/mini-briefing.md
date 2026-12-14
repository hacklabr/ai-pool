# Mini-briefing — round R12 — Cota real dos planos

> Class: RECORD — selado no fechamento da rodada; correções posteriores entram
> como adendo datado, nunca como reescrita.
> Rascunho apresentado em 2026-12-11; **aprovado por @rafaelchavesfreitas em
> 2026-12-14** ("pode registrar"). Épico #38 · Issues #39 #40 #41 #42.

## Problema

O pool não sabe quanto de cada chave já foi consumido do plano contratado (Z.ai
GLM Coding Plan, Kimi Code). Antes desta rodada, conforme o PRD vivo:

- Uma chave só sai do pool depois de 5 erros em 2 minutos, e a data de
  desbloqueio vem do texto do erro — ou de uma espera progressiva às cegas
  quando o provedor não a escreve (RF-03).
- A escolha de chave é por afinidade de conversa + a menos usada recentemente,
  sem olhar o espaço disponível no plano (RF-01).
- O painel mostra uma estimativa local, em tokens, que não conversa com a
  unidade do provedor (rodada R04).

Os dois provedores expõem uma API de uso — a mesma que o openchamber consulta
(`packages/web/server/lib/quota/providers/zai.ts` e `kimi.ts`) — que devolve as
janelas reais, o percentual consumido e a hora da renovação, usando a mesma
chave que o pool já guarda. A premissa registrada na rodada R02 ("nenhum dos
dois provedores expõe API de cota") fica superada.

## Medida de sucesso

1. **Enxergar:** toda chave Z.ai e Kimi mostra no painel a cota real, conferida
   pelo humano contra o painel do provedor.
2. **Desbloquear certo:** chave desativada por cota volta na data real de
   renovação; o motivo "acordou às cegas" zera para esses provedores.
3. **Não desperdiçar:** chave com janela estourada sai do pool pela leitura
   periódica, antes de somar 5 erros; sessão nova nunca vai para chave
   estourada enquanto houver outra utilizável.
4. **Sem regressão:** a mesma sessão continua na mesma chave (teste de
   afinidade) e a escolha de chave não ganha nenhuma chamada de rede ou banco.

## Limitações

- Endpoints **não documentados**: leitura defensiva; formato desconhecido vira
  erro explícito, nunca 0%.
- **Nunca pior que hoje:** cada comportamento novo tem o comportamento atual
  como plano B e um interruptor de configuração para desligar sem novo deploy.
- **Nenhuma chave de API em log.**
- A consulta que define o desbloqueio **não pode atrasar a resposta** ao
  cliente.
- Regra de ouro do humano: o cache de contexto precisa ser mantido — a mesma
  sessão vai sempre para a mesma chave.

## Fora de escopo

- Provedores além dos planos Z.ai/GLM Coding e Kimi Code.
- "Resete de presente" da Z.ai (escrita na conta do provedor) e saldo
  pay-as-you-go.
- Retirar a estimativa local de uso do plano (continua existindo).
- Histórico de leituras e alertas.
- Mudar o limiar de 5 erros em 2 minutos.

## Requisitos da rodada

Numerados RF-14 a RF-17 no `scope.md` (na aprovação estavam propostos como
RF-10 a 13; houve colisão com o PRD vivo — ver `deviations.md`).

- **RF-14** — leitura da cota real por chave e exibição no painel (#39).
- **RF-15** — data de desbloqueio pela leitura (#40).
- **RF-16** — escolha de chave pela folga em sessão nova, afinidade intacta (#41).
- **RF-17** — desativação antecipada por leitura periódica (#42).

## Decisões do humano na descoberta (2026-12-11)

- **Time e distribuição:** tudo com @rafaelchavesfreitas; implementação por
  subagentes da sessão.
- **Chaves usadas somente pelo pool.** A cota real serve para unidade e janelas
  corretas, data exata de renovação e base para roteamento e desativação
  antecipada — não para enxergar consumo de fora.
- **Política de escolha (a), com a regra de ouro:** "O CACHE DE CONTEXTO PRECISA
  SER MANTIDO. A mesma sessão tem que ser enviada sempre para a mesma chave. Mas
  para uma sessão nova podemos enviar para a que tenha mais folga."
- **Estrutura:** 1 épico + 4 issues de implementação, em modo direto, com
  paralelismo máximo (registro de override no épico #38).

## Porte

**COMPOSTO** — evidências: superfície de integração (duas APIs de uso não
documentadas) e mais de uma área do produto (painel, motor de roteamento,
tarefa em segundo plano). Um único tipo de usuário (admin do pool).

## Mapa de cobertura (na aprovação)

| Âncora | Profundidade | Notas |
|---|---|---|
| Problema | ●●● | — |
| Para quem / contexto | ●●● | Admin do pool; chaves usadas só pelo pool |
| Medida de sucesso | ●● | Sem linha de base: ninguém contava quantas desativações usavam espera às cegas |
| Limitações | ●●● | — |
| Fora de escopo | ●●● | — |
| Formato real das respostas | ● | Sem amostra ao vivo; só o código de referência do openchamber |
| Janelas e unidades | ●● | Qual dos dois formatos conhecidos a Kimi responde para as chaves do pool |

## Pontos abertos que a aprovação delegou ao desenho e ao aceite

- **Amostra ao vivo dos endpoints.** Sem amostra fornecida até a aprovação. O
  desenho trata os dois formatos conhecidos da Kimi e valida sem chave o
  envelope de erro; a conferência ao vivo contra o painel de cada provedor é
  critério de aceite de #39 e do épico #38.
- **Linha de base de "desativações às cegas".** Fica como nota para a
  retrospectiva: a métrica só passa a existir com esta rodada.
