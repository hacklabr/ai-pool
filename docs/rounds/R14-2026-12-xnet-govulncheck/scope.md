# Scope of round R14 — hotfix dependência: GO-2026-7051 em golang.org/x/net

> Epic: #45 · Variant: Minimal · 2026-12-14 · Origem: desvio durante a execução
> da #43 (R13) — `make ci-local` vermelho na `main` por vulnerabilidade
> pré-existente em dependência.

## Variant
minimal

## Requirements introduced
- (nenhum — correção de dependência)

## Requirements changed
- (nenhuma mudança de comportamento de produto) `golang.org/x/net` (indireta)
  v0.62.0 → v0.64.0, corrigindo GO-2026-7051 (consumo excessivo de CPU no
  processamento IDNA do `net/http`), acusada pelo `govulncheck` com traço
  chamado a partir de `internal/usage/collector.go:100`. Nenhum código alterado.
- Go 1.26.11 → 1.26.12 (`go.mod` + `Dockerfile`), corrigindo na stdlib as cinco
  vulnerabilidades GO-2026-7051, GO-2026-7052, GO-2026-7049, GO-2026-7039
  (`mime/multipart`) e GO-2026-7037 (demais em `net/http`). Nenhum código de
  aplicação alterado.

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Tag/release (decisão separada do merge)
- Outros bumps de dependência
- A correção de failover da #43 (branch própria; rebaseia sobre a `main` depois
  deste merge)

## Métricas de sucesso
`make ci-local` verde na branch — `govulncheck` sem vulnerabilidade em código
chamado (exit 0); `vet`/`test -race`/`gofmt`/`gosec` verdes. Nenhum check
desativado.

## Critérios de aceite
Espelhados na issue #45.

## Decisões
- **Hotfix em issue própria (opção A, humano 2026-12-14)** em vez de embutir o
  bump no PR da #43: destrava o gate para todas as sessões (épico #38 incluído)
  assim que mergear, e mantém um cuidado por PR. Precedente: #35 (R11).
- **Execução sem novas consultas até o PR aberto** (humano, 2026-12-14):
  veredito por critério e reconciliação registrados no ato. Merge é do humano.
- **scope.md commitado na branch da issue** (não na `main`): a `main` está com o
  gate vermelho justamente pela vulnerabilidade que esta rodada corrige.
- **Bump do Go incluído no hotfix**: GO-2026-7051, GO-2026-7052, GO-2026-7049,
  GO-2026-7039 e GO-2026-7037 são vulnerabilidades da stdlib corrigidas somente
  no Go 1.26.12. Como `go.mod` e `Dockerfile` pinavam Go 1.26.11, a imagem de
  produção continuaria vulnerável sem atualizar ambos (precedente: d769e78).
- **Gate executado com `GOTOOLCHAIN=go1.26.12`**: o gosec v2.27.1 não lê export
  data v5 do Go 1.27 instalado na máquina; nesse ambiente, a análise fica
  degradada com 200 erros de import e exit 1. Com o toolchain do `go.mod`, a
  análise é completa e nenhum check foi desativado. Candidata para retro:
  alinhar Makefile/tooling ao Go local ou atualizar o gosec quando houver
  release compatível com export data v5.
