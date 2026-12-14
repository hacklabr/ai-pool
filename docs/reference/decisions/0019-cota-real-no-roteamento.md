# ADR-0019 — Roteamento e desativação orientados pela cota real do provedor

**Status:** proposto (round R12, épico #38 — passa a `aceito` no consentimento
para implementar)

**Contexto:** os planos usados pelo pool (Z.ai GLM Coding Plan, Kimi Code)
cobram por janelas (5h, semanal, mensal), mas o pool não enxerga essa cota: a
data de desbloqueio de uma chave depende de o provedor escrevê-la na mensagem de
erro (sem ela, espera progressiva às cegas), a escolha de chave ignora o espaço
disponível e uma chave só sai do pool depois de 5 erros. A rodada R02 concluiu
que não havia API de consulta; o openchamber mostra que ela existe — não
documentada — e autentica com a própria chave do plano. Era preciso decidir
**de onde** vem a cota, **quem** a consulta, **onde** ela influencia o roteamento
e **o que acontece** quando a leitura falha.

Alternativas consideradas:

1. **Manter só a estimativa local** (soma de tokens do pool ÷ cota cadastrada) —
   rejeitada: compara tokens com a unidade do provedor, não conhece as janelas
   reais e não informa a renovação. Permanece como recurso do painel.
2. **Consultar a API no caminho do request** (antes de cada escolha de chave) —
   rejeitada: colocaria I/O de rede em todo request (ADR-0004) e um endpoint
   não documentado no caminho crítico.
3. **Job externo (cron/K8s) para ler a cota** — rejeitada pela mesma razão do
   ADR-0015: mais um componente operacional; o projeto já roda tarefas
   periódicas in-process.
4. **Escolher sempre a chave de maior folga, inclusive para sessões em
   andamento** — rejeitada por decisão de produto: quebraria o cache de contexto
   do provedor, que é o diferencial do pool (ADR de afinidade em RF-01).

**Decisão:** vamos ler a cota na API de uso do provedor com a própria chave,
atrás de uma porta única (`domain.QuotaReader`), e guardar a **última leitura de
cada chave em memória** (`domain.QuotaView`). Toda decisão de roteamento consulta
só essa memória — **nenhuma chamada de rede entra no caminho do request**. A
memória é alimentada por três pontos: a tarefa periódica, a leitura sob demanda
do painel e a leitura feita ao desativar por cota.

- **Afinidade vence folga.** Sessão em andamento continua na mesma chave, sempre.
  Só sessão nova escolhe pela folga: entre as chaves utilizáveis, exclui as
  com janela estourada e prefere a de maior espaço; o LRU continua como
  desempate e como comportamento quando não há leitura fresca.
- **Nunca pior que hoje.** Leitura ausente, vencida ou com erro nunca recusa um
  request nem desliga uma chave. Se todas as chaves de um provedor constarem
  cheias, o filtro é ignorado. Cada comportamento tem um interruptor de
  configuração.
- **A API vence o texto do erro**, que vence a espera progressiva. A correção da
  data de desbloqueio roda fora do caminho do request, depois que a chave já
  saiu do pool.
- **Leitura recusada não é prova de chave inválida**: 401/403 no endpoint de uso
  não altera estado de chave (no Kimi, uma chave de API comum é recusada ali e
  ainda assim conversa).
- **Formato desconhecido é erro explícito**, nunca zero.

**Consequências:**

- Positivas: data de desbloqueio exata; menos requisições condenadas; painel
  mostra a cota real; hot path segue só em memória; cada comportamento pode ser
  desligado sem novo deploy; nenhum esquema de banco novo.
- Negativas: dependência de endpoints **não documentados** (podem mudar sem
  aviso — os leitores ficam isolados e tratam mudança como erro explícito); uma
  chamada de leitura por chave a cada intervalo; a memória da cota nasce vazia
  a cada reinício (primeira rodada da tarefa roda logo após o início).
- Fica mais fácil: alertas e histórico de cota (fora do escopo), pois a leitura
  já está normalizada numa única forma.
- Fica mais difícil: raciocinar sobre escolha de chave exige saber a idade da
  leitura — os logs de depuração do motor passam a carregar a folga usada.

**Evidências:** `internal/domain/quota.go`, `internal/quota/`,
`internal/adapters/providerquota/`, `internal/adapters/store/quota_view.go`,
`internal/routing/engine.go` (escolha por folga),
`internal/routing/auto_disable.go` (desbloqueio pela leitura),
`cmd/aipp/main.go`, `docs/rounds/R12-2026-12-cota-real-planos/design.md`.
