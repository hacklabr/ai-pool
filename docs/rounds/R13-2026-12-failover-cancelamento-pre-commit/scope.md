# Scope of round R13 — failover: cancelamento do cliente e 2xx pré-commit

> Epic: #43 · Variant: Minimal · 2026-12-14 · Origem: investigação de "no keys
> available" recorrente nas chaves Kimi (sessão em modo direto).

## Variant
minimal

## Requirements introduced
- (nenhum — correção de comportamento já especificado)

## Requirements changed
- (nenhuma mudança de texto do PRD; o código passa a cumprir o que RF-01 e RF-03
  já dizem) **RF-01** — o chain passa a fazer failover quando o provedor responde
  2xx e falha antes do primeiro byte escrito ao cliente (antes: retornava erro
  sem tentar outra chave). **RF-03** — cancelamento do cliente e estouro do
  timeout overall deixam de contar para o limiar de 5 erros/2 min do
  auto-disable (antes: qualquer erro de rede/fluxo contava, inclusive
  `context.Canceled`).

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Erro de tier `401 does not have access to <model>` contar para auto-disable
  (issue própria, após #40 — fronteira `auto_disable.go`)
- Reativação lazy com timestamp zero no LRU (adicionar à #41 — fronteira `engine.go`)
- Um único provider por nome de modelo (`model_repo.go` `LIMIT 1`) — ADR próprio,
  após #41 e confirmação por SQL
- Limiar 5 erros/2 min, espera progressiva, leitura de cota real (épico #38)
- Failover cross-provider

## Métricas de sucesso
(1) Cinco cancelamentos de cliente em 2 min deixam o contador do auto-disable em
zero; (2) 2xx sem byte com contexto vivo → o cliente recebe a resposta da
segunda chave. Em produção: some o padrão `failover: no more keys attempts=0`
sem transição `provider_key.disable` correspondente no `audit_log`.

## Critérios de aceite
Espelhados na issue #43.

## Decisões
- **C+D antes do épico #38** — sem o fix do cancelamento, a #42 (desativação
  antecipada) reativa chave que o caminho de erro desliga de novo (flip-flop).
  `failover.go` não é fronteira de nenhuma issue do épico.
- **Erro de cancelamento não penaliza nem faz failover** — contexto acabado
  significa cliente ido ou orçamento esgotado; tentar outra chave com contexto
  morto só produziria um erro instantâneo contra a próxima chave.
- **2xx pré-commit conta como erro da chave** — provedor que responde 200 e não
  entrega byte está doente (RF-01: "erro de rede/timeout"); conta para o
  auto-disable e faz failover.
