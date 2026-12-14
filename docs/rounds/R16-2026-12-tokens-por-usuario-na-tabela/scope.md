# Scope of round R16 — Tokens 24h/7d/30d na tabela de usuários, com ordenação

> Epic: #59 · Variant: Minimal · 2026-12-14 · Origem: texto livre (@rafaelchavesfreitas,
> sessão Maestra em modo direto).

## Variant
minimal

## Requirements introduced
- RF-14 — A tabela de usuários do painel admin exibe, por usuário, os tokens
  utilizados nas últimas 24h, nos últimos 7 dias e nos últimos 30 dias (janelas
  móveis terminando agora; tokens = prompt + completion), e permite ordenar por
  qualquer coluna da tabela (ordem padrão: Usuário A→Z; ordem visível na URL).

## Requirements changed
- (nenhuma) — RF-05 (Painel admin) permanece como está; RF-14 é adição.

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Contrato do endpoint JSON `GET /api/web/admin/users` (campos da resposta não mudam).
- Paginação e filtros da lista de usuários (TODO F8 pré-existente).
- Defeito latente do `hx-swap="outerHTML"` da linha ao Desabilitar/Habilitar
  (TODO no template) — issue própria, se o humano quiser.
- Rollups (`usage_rollups`) como fonte — ver #47; outras telas; ADR; migration.

## Métricas de sucesso
- O admin identifica os maiores consumidores (24h / 7d / 30d) e ordena por
  qualquer coluna sem sair da lista; a ordem escolhida é compartilhável por URL.

## Critérios de aceite
Espelhados na issue #59 (lista "Acceptance criteria" da camada de execução).

## Decisões
- **Ordem padrão Usuário A→Z** (humano, 2026-12-14) em vez de "maior consumo 30d
  primeiro": preserva o comportamento atual e mantém a URL limpa; o ranking fica a
  um clique.
- **Fonte `usage_logs`, não rollups** (derivação técnica confirmada na triagem,
  2026-12-14): janelas móveis exatas, retenção de 90d cobre os 30d, mesma fonte
  da página de chaves e do painel de estatísticas, e #47 reporta rollups inflados.
- **Ordenação no servidor via URL** (`?sort=&order=`), sem JavaScript obrigatório —
  coerente com o painel server-rendered; links puros e estado compartilhável.
- **Sem consulta por usuário (N+1)**: uma única consulta agregada por carga de página.
- **Rodada renumerada R15→R16** (2026-12-14): a main recebeu a rodada R15 de #44 (PR #57) durante a execução desta; pela regra do fluxo (colisão de rodadas paralelas → incrementa a mais recente e re-anuncia), esta vira R16. As mensagens dos 3 primeiros commits citam R15; histórico preservado para manter estáveis os hashes já citados no veredito da issue #59.
