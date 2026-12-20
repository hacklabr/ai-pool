# Scope of round R21 — Streaming de respostas longas

## Variant
minimal — executado em modo direto (uma sessão) por decisão do humano;
issue única #81, born from free text (triagem em 2026-12-20). Dedup antes da
criação: #43 é antecedente de cancelamento/timeout no stream; #1 só menciona
os defaults documentalmente. Nenhuma duplicata desta correção.

## Contexto

Sessões de OpenCode e Mesa com `glm-5.4` estão terminando com `OpenAI Chat
stream ended without finish_reason` quando o modelo inicia a redação de uma
resposta longa. O proxy aplica hoje um orçamento total default de 10 minutos
à requisição inteira, inclusive a um stream que continua entregando chunks.
Depois do commit da resposta, um aborto pode chegar ao cliente como EOF
silencioso. O Helm expõe os timeouts de primeiro chunk e inatividade, mas não
o timeout total.

Público afetado: pessoas usando coding agents através do pool, sobretudo em
tarefas com documentos longos e baixa velocidade de geração. A interrupção
obriga a repetir a geração e seu custo.

Aprovação do briefing em 2026-12-20, mensagem literal do humano: "aprovado".

## Requirements introduced

- (nenhum)

## Requirements changed

- **RF-02 — Proxy OpenAI-compatible:** antes, o timeout total default de 10
  minutos podia cortar um stream ativo, e um aborto depois do início da
  resposta podia terminar sem um evento SSE explícito. Agora, um stream com
  atividade normal não é interrompido por esse default; os limites de primeiro
  chunk e inatividade continuam protegendo contra resposta travada; abortos
  pós-commit são comunicados explicitamente no SSE; o comportamento de timeout
  é configurável pelo Helm e refletido na documentação.

## Requirements discontinued

- (nenhum)

## Out of scope for this round

- Alterações no OpenCode ou no Mesa.
- Mudanças de roteamento, afinidade, seleção de chaves ou failover pós-commit.
- Soluções específicas para um provedor ou modelo.
- Remoção dos timeouts de primeiro chunk ou inatividade.
- Migrations, mudanças no modelo de dados ou deploy em produção.

## Métricas de sucesso

1. Um stream com atividade contínua ultrapassa o antigo limite total de 10
   minutos e chega ao encerramento normal do provedor.
2. Um aborto pelo proxy depois do início da resposta produz uma falha SSE
   explícita, em vez de apenas o erro genérico de `finish_reason` ausente.
3. Não há regressão nos timeouts de primeiro chunk e inatividade.

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #81 | Proxy SSE + configuração Helm + testes + documentação da RF-02 e da rodada | branch `fix/r21-streaming-respostas-longas`; worktree próprio declarado após o consentimento de implementação |

Cobertura requisito × issue: RF-02 (alterado) → #81. Sem tarefas filhas e sem
branch de épico. Reconciliação conduzida pelo facilitador na mesma sessão;
PR único para a `main`.

## Critérios de aceite (observáveis, verificáveis por terceiro)

1. Um stream que permanece ativo além do antigo limite total pode continuar
   até o encerramento normal do provedor, sem corte pelo default de 10 minutos.
2. As proteções de primeiro chunk e de inatividade continuam abortando streams
   que realmente param de responder.
3. Um aborto pelo proxy depois do início da resposta produz um evento SSE de
   erro explícito, em vez de terminar silenciosamente sem explicação.
4. O Helm permite configurar o comportamento de timeout e a documentação de
   referência corresponde ao código entregue.
5. Os testes de regressão e os checks do projeto passam.
