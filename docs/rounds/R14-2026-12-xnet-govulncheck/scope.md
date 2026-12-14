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
