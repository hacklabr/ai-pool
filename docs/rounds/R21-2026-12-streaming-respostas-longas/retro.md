# Retro of round R21 — Streaming de respostas longas

## Round signals
- **Specification gaps:** 0. O briefing aprovado cobriu comportamento, proteções preservadas, erro terminal e limites de escopo.
- **New requirements discovered in Stage 3:** 0. Nenhuma demanda nova foi aberta durante a implementação.
- **Late infeasibilities:** 0. A avaliação técnica anterior à implementação se manteve válida.
- **Documentation contradictions (`doc-bug`):** 0 novas issues. A referência cruzada da RF-21 ao antigo overall foi ajustada na própria rodada para não contradizer a RF-02.
- **Registered overrides:** 0. Não houve contestação de variante, critérios ou reconciliação.
- **Feedback:** 0 registros nesta rodada. O teste do sintoma em produção fica para depois do deploy, que estava fora do escopo.

## Process learnings

- Timeouts de inatividade e de primeira resposta protegem contra travamento sem impor uma duração máxima a trabalho que continua produzindo. Um teto absoluto para coding agents precisa ser uma opção explícita, não um default curto.
- O teste do transporte precisa incluir o contrato visível ao cliente. Antes desta rodada, um EOF silencioso era tratado como caminho aceitável de erro; os novos testes verificam o envelope OpenAI, o `[DONE]` e a ausência de `finish_reason` fabricado.
- Testes com molduras SSE parciais e com erro simultâneo ao fechamento do canal expõem falhas que um happy path com chunks completos não alcança. Esses casos ficaram como guarda permanente.
- A verificação foi executada pelo implementador e repetida pelo facilitador, incluindo 20 repetições dos testes novos com race detector. Repetir o gate no ponto de aceite evidenciou o resultado sem depender de auto-declaração.
