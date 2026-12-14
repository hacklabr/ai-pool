# Retro — R14 (issue #45)

## O que funcionou
- Hotfix separado (opção A) destravou o gate para todas as sessões assim que
  mergeou, sem misturar segurança com o fix de comportamento da #43.
- Diagnosticar a toolchain antes de escolher a correção evitou dois erros:
  achar que era só reinstalar binário (govulncheck/gosec estavam compilados com
  go1.26) e achar que bump de x/net bastava (stdlib seguia vulnerável).

## Candidatas
- Mesma candidata de tooling da R13 (gosec × export data v5 / alinhar Makefile
  ao Go local). CI já lê `go-version-file: go.mod` e o Dockerfile segue o go.mod,
  então o bump propaga sozinho.
- Comentário do Dockerfile estava desatualizado ("go 1.26.6" quando já era
  1.26.11): vale lembrar de atualizar comentário de versão junto do bump.
