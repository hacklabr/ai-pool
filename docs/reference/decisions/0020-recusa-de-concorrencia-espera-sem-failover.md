# ADR-0020 — Recusa de concorrência espera em vez de fazer failover; saturação reativa por chave

**Status:** aceito (round R18, épico #65)

**Contexto:** os planos Z.ai GLM Coding e Kimi Code limitam quantas requisições
podem estar em curso ao mesmo tempo na conta. O pool não sabia disso: a recusa
chegava como 403/429, entrava no `FailureRetryable`, contava como erro da
chave e, com cinco em dois minutos, a chave saía do pool com "nova tentativa
agendada" (espera progressiva de 1 min até 24 h) — uma chave Kimi com 85% da
cota livre ficou fora por esse motivo (produção, 2026-12-14). A requisição
recusada ainda migrava de chave, desperdiçando o cache de contexto da conversa.
O valor do limite não é publicado (Kimi) ou muda sem aviso (Z.ai: relatos de
5 → 3 → 1), e o sinal varia: Kimi responde 403 (produção) ou 429 (documentação
oficial) com o texto "concurrent request limit"; a Z.ai responde 429 com o
código 1302 (ou 3009) e, em alguns casos, derruba a conexão sem resposta.

Alternativas consideradas:

1. **Limite configurado de simultâneas por chave** (com default por plano) —
   rejeitada pelo humano: "eu não acho que precisemos definir o número de
   conexões simultâneas"; o valor real é desconhecido e volátil.
2. **Só deixar de penalizar a chave e seguir pelo failover** (RF-20 isolada) —
   necessária como estanco, mas insuficiente: continua migrando a conversa em
   andamento e desperdiçando o cache de contexto, e segue bombardeando o
   provedor com requisições condenadas no pico.
3. **Migrar para outra chave ao estourar o teto de espera** — rejeitada pelo
   humano: "Não quero migrar para outra chave enquanto retornar 429 com
   identificação de limite de concorrência"; devolver erro do pool também não —
   o que se repassa é o **429 original do provedor**.

**Decisão:** a recusa de concorrência identificada pelo corpo da resposta
(texto "concurrent request limit"/"concurrency limit" em 403 ou 429; código
1302/3009 na Z.ai) **nunca penaliza a chave** e **espera em vez de fazer
failover**. A saturação de uma chave é **reativa**: não há número configurado
— o provedor sinaliza o limite, o pool marca a chave como ocupada e obedece;
o pool conta as requisições em curso por chave, em memória, para saber quando
a vaga abre. Requisição com afinidade espera a vaga **na própria chave**;
requisição de sessão nova escolhe entre chaves não-ocupadas e, com todas
ocupadas, espera na fila do provedor. A espera tem **teto configurável por
chave** (default 5 min, limitado pelo tempo total do request); ao estourar com
a chave ainda recusando, o cliente recebe o **429 original do provedor**, no
formato original (o SDK retenta). Nenhuma chamada de rede ou banco entra na
escolha nem na espera. Cada comportamento tem interruptor
(`AIPP_KEY_WAIT_ENABLED`, `AIPP_CONCURRENCY_COOLDOWN`); com a fila desligada,
vale só a não-penalização com resfriamento curto e failover como antes.

Isso cria uma exceção na regra de failover do RF-01 (401/403/429/5xx/rede →
próxima chave) e estende a ADR-0019: **afinidade vence folga** e **afinidade
não migra por ocupação**.

**Consequências:**

- Positivas: chave sadia nunca sai do pool por concorrência; a conversa em
  andamento fica na sua chave e preserva o cache de contexto; no pico, o efeito
  é espera (visível em métricas), não erro nem desativação; nenhum número para
  configurar ou manter atualizado; hot path segue só em memória.
- Negativas: uma requisição com afinidade pode esperar até o teto (5 min por
  default) antes de responder — decisão consciente do humano; o em-voo do pool
  é uma estimativa (cliente externo usando a mesma chave não é visto — a
  sondagem periódica cobre, com espera possivelmente maior); a saturação se
  perde no restart (a primeira rajada reaprende).
- Fica mais fácil: raciocinar sobre o pico — o painel mostra "ocupada" e as
  métricas de espera.
- Fica mais difícil: o debug de latência exige distinguir espera por vaga de
  tempo do provedor — os logs e métricas de espera existem para isso.

**Não coberto (registrado):** a Z.ai, em alguns casos, derruba a conexão em
vez de responder — chega como erro de rede, sem corpo para classificar, e segue
o caminho de hoje.

**Evidências:** `internal/routing/concurrency.go` (detector),
`internal/routing/slots.go` (em-voo, saturação, filas), `internal/routing/failover.go`
(ramo de concorrência), `internal/routing/engine.go` (ocupadas fora da escolha
de sessão nova), `internal/config/config.go` (interruptores),
`internal/observability/metrics.go`, `web/templates/pages/keys.html`,
`docs/rounds/R18-2026-12-requisicoes-simultaneas/design.md`.
