# Scope of round R18 — Requisições simultâneas

## Variant
condensed — executado em modo direto (uma sessão) por decisão do humano;
épico #65, filhas #66 #67 #68.

## Contexto

O pool derruba chaves sadias quando o provedor recusa por limite de requisições
simultâneas: cada recusa conta como erro da chave e, com cinco em dois minutos,
a chave sai do pool com "nova tentativa agendada" — espera que cresce a cada
ciclo. A captura de produção de 2026-12-14 mostra uma chave Kimi com 85% da
cota livre fora do pool por esse motivo. Esta rodada inverte a lógica para a
recusa de concorrência: o provedor sinaliza o limite, o pool obedece — a chave
não é penalizada, a conversa em andamento espera a vaga na própria chave (sem
desperdiçar o cache de contexto), a conversa nova evita a chave ocupada. Entra
também a lacuna do painel: o botão "Desativar" em chave auto-desativada.

## Requirements introduced
<!-- Novos RFs/RNFs criados nesta rodada. Entram no PRD vivo no ramo de
     documentação da rodada, que só chega à main na reconciliação. -->
- RF-20 — **Recusa por limite de requisições simultâneas nunca bloqueia a
  chave.** Sinal de concorrência: HTTP 403 ou 429 cujo corpo indica limite
  simultâneo — Kimi: texto "concurrent request limit"; Z.ai: 429 com código
  `1302` ou `3009` (ou texto de concorrência). Recusa assim identificada não
  conta para o limiar de auto-desativação nem dispara a espera progressiva; a
  chave entra em resfriamento curto (configurável, default 5 s), durante o
  qual sessões novas preferem outras chaves; a requisição recusada segue pelo
  failover como hoje (até a fila da RF-21). O classificador de erro marca a
  recusa como `rate_limit` (não `auth` nem `quota`) e a camada do limite como
  `concurrency`; tentativas recusadas não geram linha em `usage_logs` (só a
  resposta entregue é registrada — invariante da #43), então a visibilidade é
  pela auditoria (`provider_key.cooldown`, motivo `rate_limited`, na entrada em
  resfriamento), pela métrica `aipp_key_concurrency_refusals_total{provider}` e
  pelo log. Um único detector
  no pacote de roteamento serve ao roteamento e ao teste de chaves (regra da
  #33 passa a valer também para 429). (#66)
- RF-21 — **Vaga por chave e fila de espera.** O pool conta, em memória, as
  requisições em curso por chave e marca como **ocupada** a chave que o
  provedor recusou por concorrência — sem número configurado de simultâneas.
  Requisição com afinidade cuja chave está ocupada espera a vaga nela e não
  migra enquanto durar a recusa; a vaga abre quando uma requisição em curso na
  chave termina (ou por sondagem curta). Requisição de sessão nova escolhe
  entre chaves não-ocupadas; com todas ocupadas, espera na fila "qualquer
  chave" do provedor. Espera máxima configurável por chave (default global de
  5 min, `AIPP_KEY_WAIT_CAP`), sempre limitada pelo tempo total do request; ao
  estourar com a chave ainda recusando, o cliente recebe o 429 original do
  provedor, no formato original. Nenhuma chamada de rede ou banco entra na
  escolha nem na espera. O painel mostra "ocupada" e há métricas de em-voo,
  recusas, espera, fila e estouro. Interruptor (`AIPP_KEY_WAIT_ENABLED`, ligado)
  desliga a fila sem deploy — fica só a RF-20. (#67)
- RF-22 — **Admin pode desativar manualmente chave auto-desativada.** O cartão
  de chave `auto_disabled` passa a oferecer "Desativar" ao lado de "Forçar
  reativação". A transição `auto_disabled → manual_disabled` limpa a data
  agendada, registra o estado anterior na auditoria e tira a chave das
  candidatas do LRU; o agendador nunca a reativa. Em chave ativa, "Desativar"
  continua como hoje; "Forçar reativação" continua sujeito à guarda da RF-18.
  (#68)

## Requirements changed
<!-- RFs/RNFs existentes modificados nesta rodada, com o resumo da mudança. -->
- RF-01 — **before:** failover transparente entre chaves em 401/403/429/5xx/
  erro de rede, sempre para a próxima chave. **now:** exceto recusa de
  concorrência identificada (RF-20/RF-21) — sessão em andamento espera a vaga
  na própria chave (não migra por ocupação); sessão nova evita chave ocupada e,
  com todas ocupadas, espera na fila do provedor. O failover para outra chave
  continua para os demais erros.
- RF-03 — **before:** toda falha recuperável conta para o limiar de 5 erros em
  2 min; a regra da #33 (403 de concorrência é transitório) vale só no teste
  de chaves. **now:** recusa de concorrência não conta nem dispara a espera
  progressiva (RF-20); o detector compartilhado faz a regra da #33 valer
  também para 429 no teste de chaves.
- RF-05 — **before:** chaves com 4 estados visuais, "Desativar" só em chave
  ativa, sem noção de ocupação. **now:** estado "ocupada" (RF-21), campo
  "espera máxima por vaga" por chave (RF-21) e "Desativar" também em chave
  auto-desativada (RF-22).
- RNF-O — **before:** 8 métricas Prometheus. **now:** mais as de concorrência
  (recusas por provedor, em-voo, tempo de espera, fila, estouro do teto).

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Tamanho mínimo/máximo de contexto como critério para migrar entre chaves.
- Mudar o limiar de 5 erros em 2 minutos ou a espera progressiva para os
  demais motivos.
- Provedores além dos planos Z.ai GLM Coding e Kimi Code.
- Detecção do "connection reset" da Z.ai sem corpo de erro (não há o que
  classificar; registrado como limitação).
- Mudar a regra de afinidade (prefixo da conversa, `X-Conversation-ID`, TTL).

## Estrutura de execução

| Ordem | Issue | Entrega | Depende de | Paralelismo |
|---|---|---|---|---|
| 1 | #66 | Nunca bloquear por concorrência (RF-20) | — | sozinha primeiro — estanca a produção e mexe nos mesmos arquivos do roteamento que a filha 2 |
| 2 | #67 | Vaga por chave e fila de espera (RF-21) | #66 | depois da #66 |
| 3 | #68 | Botão "Desativar" em chave auto-desativada (RF-22) | — | em paralelo com #66/#67 (não toca `internal/routing/`) |

Cobertura requisito × issue: RF-20 → #66 · RF-21 → #67 · RF-22 → #68.
Documentação da rodada (pasta, PRD vivo, jornadas, arquitetura, ADR-0020) no
ramo `docs/r18-requisicoes-simultaneas`, que entra na `main` na reconciliação,
depois das filhas. A reconciliação é conduzida pelo facilitador na mesma
sessão, ao fechamento do épico #65.
