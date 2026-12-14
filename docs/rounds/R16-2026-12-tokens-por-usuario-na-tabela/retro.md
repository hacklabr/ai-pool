# Retro — R16 (issue #59)

> Rodada renumerada de R15 para R16 (colisão com a R15 de #44, PR #57) — ver `deviations.md`.

## Sinais do round
- **Lacunas de especificação:** 0 — o design saiu da leitura do código na triagem
  (fonte `usage_logs` × rollups, índice disponível, `FILTER` ligado a um só
  agregado, contrato JSON a preservar); nenhuma dúvida de requisito na execução.
- **Novos requisitos descobertos na execução:** 0.
- **Inviabilidades tardias:** 0.
- **Contradições doc × código (`doc-bug`):** 0 — o PRD não descrevia a tabela;
  ganhou o RF-14 no mesmo PR.
- **Overrides registrados:** 0.
- **Desvios declarados durante a execução:** 1 (numeração da rodada); na
  reconciliação: 0.
- **Feedback de produto/processo:** 0 — zero por 3 meses é suspeita, não
  perfeição (consolidação entre rodadas segue no roadmap).

## O que funcionou
- Modo direto numa demanda pontual: triagem → consentimento → implementação →
  veredito na mesma sessão, com uma única pergunta real (ordem padrão) e zero
  perguntas deriváveis.
- Derivar antes de perguntar: as decisões técnicas vieram do repositório, e o
  humano só confirmou.
- Especialista pegou o próprio bug (comparador de `last_login` sem inverter
  `desc` entre valores presentes) com o teste, antes do commit.
- Facilitador re-executou gate e integração (Postgres descartável) em vez de
  registrar o relato do especialista — e a segunda execução, pós-rebase, foi a
  que valhou o estado que o humano vai mergear.

## Aprendizados de processo
- **Colisão de número de rodada com uma sessão paralela (#44 → R15):** relistei
  `docs/rounds/` na triagem, mas a outra rodada nasceu depois, na mesma janela.
  O fluxo já prevê "renumerar a mais recente e re-anunciar"; faltou relistar
  **na hora do push/PR**, não só na triagem. Candidata: o especialista de
  operações conferir `docs/rounds/` da `main` recém-buscada antes de abrir o PR.
- **Worktree fora da convenção:** nasceu em `ai-pool-wt/59` (diretório irmão)
  em vez de `.worktrees/<slug>/` dentro do repo — prática do próprio repositório
  (15 worktrees lá). Inócuo para a tarefa, mas quebra a higiene de
  `git worktree list` e caminhos relativos de ferramentas. Correção: nomear o
  caminho completo `.worktrees/<slug>/` na delegação ao ops.
- **Higiene de worktrees do repositório:** `git worktree list` mostra 16
  worktrees além do principal — vários de issues já entregues (#18, #27,
  #39–#42, #44, r12-*). Não removidos nesta rodada (não são desta tarefa; podem
  conter trabalho não mergeado). Candidata a limpeza deliberada, com verificação
  de trabalho não mergeado antes de cada remoção.
- **Branch desatualizada ao abrir o PR:** a `main` andou 9 commits durante a
  execução; o gate local rodava sobre a base antiga. Rebase + re-execução do
  gate custou uma rodada extra. Candidata: rebasear sobre a `main` e re-executar
  o gate **antes** de abrir o PR, sempre que a execução passe de ~30 min.
- **Cookbook do plugin desatualizado:** `cookbook-github.md` §6 afirma escopo só
  `read:project`; o token real tem `project` — escrita no board funciona.
  Candidata a correção no plugin (fora deste repositório).
- **Tipo nativo de issue:** a org expõe `Task`/`Bug`/`Feature` (não
  `enhancement`); mapear demanda de produto → `Feature` já na criação.
- **Referências frágeis na arquitetura:** `docs/reference/architecture.md` cita
  `usage_repo.go:687-695` (stubs de partição) — intervalo de linhas que cada
  mudança no arquivo desloca (esta rodada incluiu +63 linhas acima). Candidata
  a trocar por referência por símbolo (`EnsureFuturePartitions`), via doc-bug.
- Mesma candidata de tooling da R13/R14 (gosec × export data v5;
  `GOTOOLCHAIN=go1.26.12` no gate).
