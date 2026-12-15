# Mini-briefing — round R18 — Requisições simultâneas

> Class: RECORD — selado no fechamento da rodada; correções posteriores entram
> como adendo datado, nunca como reescrita.
> Rascunho apresentado e **aprovado por @rafaelchavesfreitas em 2026-12-15**
> ("sim, registre"). Épico #65 · Issues #66 #67 #68. Descoberta em modo
> profundo (demanda nascida de texto livre), sessão em modo direto.

## Problema

O pool trata a recusa de **limite de requisições simultâneas** como erro da
chave. Cada recusa conta para o limiar de auto-desativação; com cinco em dois
minutos a chave sai do pool com motivo `parse_failed_retry` ("nova tentativa
agendada") e a espera para voltar cresce a cada ciclo (1 min → 24 h). Em
produção (2026-12-14), a chave "kimi rafael (gmail)" foi auto-desativada com
85% da cota livre por esse motivo — enquanto o provedor só pedia para esperar
as requisições em curso terminarem.

Dois agravantes no mesmo período:

- A requisição recusada **migra para outra chave** pelo failover. Para uma
  conversa em andamento, isso desperdiça o cache de contexto do provedor e
  consome muitos tokens — a conversa fica transitando entre chaves.
- Em chave auto-desativada, o painel só oferece "Forçar reativação". O admin
  não consegue **desativar de vez** uma chave cuja conta não tem plano de
  código ativo sem esperar o horário agendado (lacuna que apareceu com a regra
  da chave sem plano, RF-18).

## Para quem

Os ~30 usuários do pool, conversando via OpenCode com os planos Z.ai GLM
Coding e Kimi Code — a concorrência é o gargalo do horário de pico — e o admin
do pool na tela de chaves.

## Medida de sucesso

1. **Nenhuma chave sai do pool por recusa de concorrência** — a auditoria não
   registra auto-desativação com esse motivo.
2. **Conversa em andamento nunca migra de chave por ocupação** — o cache de
   contexto é preservado.
3. **No pico, o cliente percebe espera** (curta, visível em métricas), nunca
   erro novo nem desativação.

## Comportamento decidido

- **Sinal de concorrência:** HTTP 403 ou 429 cujo corpo indica limite
  simultâneo — Kimi: texto "You've reached your concurrent request limit"
  (em 403 ou 429: a captura de produção mostra 403, a documentação oficial
  lista 429 com o mesmo texto); Z.ai: 429 com código `1302` ou `3009`.
  Recusa assim identificada **nunca conta para a auto-desativação** nem
  dispara a espera progressiva; a chave fica alguns segundos em resfriamento
  para sessões novas (RF-20, filha #66 — estanca a produção).
- **Saturação reativa, sem número configurado.** Não há cota de simultâneas
  por chave: enquanto o provedor aceita, despacha; quando recusa por
  concorrência, a chave fica **ocupada** e quem chega espera a vaga. O pool
  conta as requisições em curso por chave (em memória) para saber quando a
  vaga abre (RF-21, filha #67).
- **Afinidade espera, não migra.** Requisição com afinidade cuja chave está
  ocupada espera nela, sem migrar enquanto durar a recusa de concorrência.
  Conversa nova vai para chave não-ocupada; com todas ocupadas, espera na
  fila "qualquer chave" do provedor (RF-21).
- **Espera máxima configurável na chave, default 5 minutos**, sempre limitada
  pelo tempo total do request (10 min). Ao estourar com a chave ainda
  recusando: o cliente recebe o **429 original do provedor**, no formato
  original — o SDK retenta; sem erro novo, sem migração (RF-21).
- **"Desativar" em chave auto-desativada:** a chave passa a
  `manual_disabled`, sem data de reativação; o agendador nunca a reativa; a
  ação é auditada (RF-22, filha #68).

## Restrições

- Hot path em `net/http` puro, sem I/O na escolha de chave nem na espera
  (ADR-0004, ADR-0019); **afinidade vence folga** e, agora, **afinidade não
  migra por ocupação** (ADR-0020).
- Timeouts do request (primeiro byte 5 min, total 10 min) limitam qualquer
  espera; a espera acontece antes do envio ao provedor.
- Estado em memória, 1 réplica (RNF-P, ADR-0001).
- Cada comportamento novo tem interruptor de configuração e o comportamento
  atual como plano B ("nunca pior que hoje").
- Limiar de 5 erros em 2 min e espera progressiva dos demais motivos ficam
  intocados.

## Fora de escopo

- Tamanho de contexto como critério de migração entre chaves.
- Mudança no limiar de auto-desativação ou na espera progressiva para outros
  motivos.
- Provedores além dos planos Z.ai GLM Coding e Kimi Code.
- Detecção do "connection reset" da Z.ai sem corpo de erro (registrado como
  não coberto — `design.md` e `architecture.md`).

## Requisitos da rodada

Numerados RF-20 a RF-22 no `scope.md` (sem colisão: o PRD vivo vai até RF-19).

- **RF-20** — recusa por limite simultâneo nunca bloqueia a chave (#66).
- **RF-21** — vaga por chave e fila de espera, com prioridade para requisições
  com afinidade (#67).
- **RF-22** — admin pode desativar manualmente chave auto-desativada (#68).

## Decisões do humano na descoberta (2026-12-15, verbatim)

1. Sobre o valor do limite: "eu não acho que precisemos definir o número de
   conexões simultâneas. se o provedor retornar o status 429 (com 1302 no z.ai
   e com "You've reached your concurrent request limit" no kimi) é pq atingiu
   o limite e então começamos a esperar."
2. Sobre o teto de espera: "30s não é suficiente, as requisições as vezes
   levam vários minutos. Vamos deixar esse valor configurável na chave, com
   default de 5 minutos. Não quero migrar para outra chave enquanto retornar
   429 com identificação de limite de concorrência."
3. Sobre sessão nova com todas as chaves ocupadas: "entra numa fila 'qualquer
   chave' e espera pelo tempo configurado."
4. Sobre o estouro do teto (proposta: repassar o 429 original ao cliente):
   "siga como proposto".

## Fatos derivados na descoberta (código e documentação pública)

- **Kimi Code** — a referência oficial de erros lista "Concurrent Request
  Limit" como **429** ("You've reached your concurrent request limit. Please
  wait for your ongoing requests to finish and try again."), disparado por
  política de risco e sem relação com a cota restante; terceiros observam
  **403** com o mesmo texto. O número de simultâneas do plano não é publicado.
- **Z.ai GLM Coding Plan** — a concorrência aparece como **429 + código
  `1302`** ("conta atingiu o limite de taxa/concorrência"; o cliente oficial
  da Z.ai classifica `1302` como limitação repetível); há relatos de `code
  3009 "model concurrency limit"` e, no endpoint Anthropic, da conexão ser
  derrubada sem resposta. O `classifyZai` do pool não conhece `1302`/`3009`.
  O limite por plano não tem tabela estática (aparece no console) e tem
  mudado (relatos de 5 → 3 → 1 para modelos GLM-5).
- **Código (verificado em 2026-12-15):** `ClassifyStatusCode` põe 403 e 429
  em `FailureRetryable`; `FailoverChain` chama `OnKeyFailed` em toda falha
  recuperável; `RecordError` conta todas; sem data no corpo →
  `parse_failed_retry` + espera progressiva. `ClassifyErrorClass(403)` grava
  `auth` sem olhar o corpo. O regex de concorrência só existe em
  `key_tester.go` (`isTransientLimit403`, regra da #33). Não há contador de
  requisições em curso por chave; o LRU não implementa resfriamento.
  `TransitionToManualDisabled` não filtra por status (já funciona a partir de
  `auto_disabled`, zera `disabled_until`); o agendador só lista
  `auto_disabled` com data; `keys.html` mostra "Desativar" apenas para
  `enabled`.
- **Ciclo de vida:** a janela "em curso" cabe exatamente numa iteração do
  `FailoverChain.Execute` (resolve → envia → `HandleResponse` só retorna
  quando o stream termina). Timeouts: primeiro byte 5 min, chunk ocioso 3 min,
  total 10 min.
