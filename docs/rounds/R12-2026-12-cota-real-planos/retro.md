# Retro of round R12 — Cota real dos planos

<!-- Preenchida no fechamento (2026-12-14). Os sinais abaixo são o termômetro
     da qualidade das etapas anteriores — e a matéria-prima da consolidação
     cross-round, que segue na roadmap. Class: RECORD. -->

## Round signals

- **Specification gaps:** 2 — (1) os critérios de aceite 1 e 2 da #39 previam
  janela "5h, semanal e mensal", mas os provedores não devolvem janela mensal
  de modelo para os planos do pool (Deviation 11); (2) o desenho técnico
  assumiu os formatos do código de referência do openchamber, e as respostas
  reais divergiram em três pontos (corpo vazio da Kimi, resposta híbrida,
  `code:500` "no coding plan" da Z.ai — Deviation 10). Os dois só eram
  observáveis com leitura autenticada: o desenho declarou o risco e o
  transformou em critério de aceite ao vivo; o custo foi um ciclo de correção
  nos leitores, dentro da rodada e antes do merge.
- **New requirements discovered in Stage 3:** 1 demanda aberta a partir do
  teste local — #60 (polimento do painel do RF-14 e o novo RF-18, "chave sem
  plano de código ativo permanece inativa"), quinta issue do épico.
- **Late infeasibilities:** 0 — tudo que o teste real revelou foi corrigido
  dentro da rodada, antes do merge (timeout do leitor, classificação de conta
  sem plano, idempotência do poller, conversão da chave com retorno agendado,
  duplicidade de `groupThousands`).
- **Documentation contradictions (`doc-bug`):** 1 corrigida na reconciliação —
  o PRD (RF-09) e as jornadas (item 2.7) afirmavam que "apenas convites
  auditam", falso desde a #19 (R03). Nenhum `doc-bug` ficou aberto.
- **Registered overrides:** 1 — variante × modo: Condensed executado em modo
  direto (1 épico + 4 issues de implementação em paralelo), decisão do humano
  registrada no épico #38. Direção: para cima (Minimal → Condensed).
- **Feedback:** 1 — feedback do humano no teste local ("a leitura da tela está
  ruim … quando não há plano de coding ativo a chave deve permanecer inativa"),
  que gerou a #60.

## Process learnings

- **Endpoint não documentado pede amostra autenticada antes do desenho.** A
  pergunta "existe uma amostra ao vivo?" ficou aberta na aprovação do briefing
  (o ambiente local não estava de pé). Na próxima demanda com integração não
  documentada, a amostra real (mascarada) é critério de saída do desenho — o
  ambiente local com o dump teria poupado o ciclo de correção dos leitores.
- **"CI verde" de PR empilhado não prova que a `main` fica verde.** As
  checagens de #50 e #54 estavam verdes sobre uma junção antiga com a `main`;
  ao trazê-la, apareceu a colisão `groupThousands` (#44 × fundação) em TODOS os
  ramos. Regra que passou a valer: integrar a `main` no topo da pilha e rodar os
  portões na árvore resultante antes do primeiro merge — foi feito na #60, mas
  só depois de o agente de operações parar a sequência a tempo.
- **A ordem de merge é decisão de engenharia, não dogma.** O ramo do topo (#62)
  continha a pilha inteira, a `main` e a deduplicação: mergeado primeiro,
  trouxe tudo de uma vez (Deviation 21). O custo é topológico — dois PRs
  (#52 e #53) fecharam sem merge próprio —, não de conteúdo.
- **Paralelismo com fronteiras de arquivo declaradas funcionou.** Quatro
  subagentes em paralelo, cada um confinado aos seus arquivos, geraram
  conflitos só nos compartilhados previstos (README, INSTALL, testes de
  configuração) e um conflito semântico (auxiliar duplicado) que só apareceu
  com a `main`. A verificação por critério com evidência executada — nunca a
  palavra do implementador — pegou: correção não bloqueante do desbloqueio,
  idempotência do poller e a regra de conversão.
- **O ambiente local com dados reais é a melhor revisão de desenho.** A lista
  de achados que só ele produziu: formato real das respostas, ausência de
  janela mensal, contas sem plano, regravação de auditoria a cada rodada,
  chaves acordadas pelo agendador sem plano, legenda quebrada, teto de timeout
  sem efeito. Recomendação: subir o ambiente de teste local no início da onda 1
  da próxima rodada com integração externa.
- **Transporte do provedor de modelos.** Os subagentes no modelo padrão
  caíram três vezes por falta de chaves/cota do próprio pool (ironia
  registrada); a retomada em outro modelo (k3.1-pro) resolveu, e a instrução
  de commitar a cada passo coerente evitou perda de trabalho.
- **Segurança do dump.** O `dump.sql` da raiz é de produção e traz as chaves
  em texto puro: os agentes só reportaram metadados; o arquivo segue fora do
  `.gitignore` da `main` até a #46 entrar; a cópia local ficou num volume
  Docker isolado (`aipp-r12`), a remover ao final.
- **Achados para quem mantém o plugin Maestra** (divergências entre a
  documentação e a ferramenta, encontradas nesta rodada):
  1. `reference/instrumentation.md` nomeia os campos do registro de override e
     do evento D de forma diferente da ferramenta (`type`/`contested_criterion`/
     `stated_reason` × `override_type`/`disputed_criterion`/`declared_reason`).
  2. Cookbook GitHub: `link-task` exige o `sub_issue_id` como inteiro (texto
     dá 422) e `add-to-board` é automático neste repositório.
  3. `maestra-config` não está instalado neste ambiente: a migração da
     configuração legada (`.maestra/` → ramo `__maestra_config__`) foi feita à
     mão pelo especialista de operações.
  4. A ferramenta de worktree do host (`worktree_create`) cria fora de
     `.worktrees/`, divergindo da convenção do kernel; foi removida e recriada.
  5. `docs/rounds` tem um buraco de numeração (R09) e rodadas paralelas de
     outras sessões (R13–R15) rodando no mesmo repositório no mesmo dia: a
     regra "relistar antes de gravar" funcionou, mas não há bloqueio contra
     colisão de numeração entre sessões.
- **Consolidação cross-round:** segue na roadmap; este registro está pronto
  para ela.
