# Retro — R13 (issue #43)

## O que funcionou
- A investigação anterior localizou os dois defeitos com referência de linha; a
  issue nasceu com critérios testáveis e a implementação saiu sem retrabalho de
  escopo.
- O e2e com `streamSSE` real pegou um deadlock que o teste de unidade com mock
  não via — ficou como guarda permanente.
- A verificação do facilitador com gates executados (não auto-declaração) pegou
  a regressão de usage duplicado antes do PR.

## O que não funcionou / candidatas
- **Tooling × toolchain local**: `govulncheck`/`gosec` estavam compilados com
  go1.26 e o PATH tinha go1.27.4; recompilados, o gosec passou a falhar por não
  ler export data v5 (análise degradada, 200 erros de import). Gate rodado com
  `GOTOOLCHAIN=<versão do go.mod>`. Candidata: alinhar o Makefile/tooling ao Go
  local ou atualizar o gosec quando houver release compatível com export data
  v5. (Também afetou a R14.)
- **`"stream overall timeout"` como erro de string** (`stream.go`): hoje o chain
  não penaliza porque o ctx dele (criado antes, mesma duração) estoura primeiro
  — correto, mas implícito e frágil. Candidata: erro sentinela.
- **Briefing com premissa errada**: afirmava que existia mock de
  `FailoverExecuter` em `server_test.go`; não havia. Custo pequeno (stub criado).
- **Cobertura**: `ResolveKeyWithAffinity` não tem `engine_test.go`; o caminho de
  afinidade para chave desabilitada foi verificado só por leitura. Vai como item
  na #41 (escolha por folga), junto com o timestamp da reativação lazy.

## Pendências para a sequência (tabela da investigação)
- Item F (reativação lazy com timestamp zero no LRU) → adicionar à #41.
- Erro de tier 401 no auto-disable → issue própria após #40 (fronteira
  `auto_disable.go`).
- Um único provider por nome de modelo (`model_repo.go LIMIT 1`) → ADR após #41
  e confirmação por SQL.
