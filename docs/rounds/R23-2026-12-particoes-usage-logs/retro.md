# Retro of round R23 — Partições automáticas

## Round signals
- **Specification gaps:** 0. D10/D9 já decidiam CronJob K8s e retenção por DROP; o desenho aprovado só materializou as decisões registradas.
- **New requirements discovered in Stage 3:** 0.
- **Late infeasibilities:** 0. (`pg_partition_tree` → `pg_inherits` foi ajuste de implementação declarado em `deviations.md`, não infeasibilidade.)
- **Documentation contradictions (`doc-bug`):** 0 novas issues. `architecture.md` §5/§7/§8 e PRD §5 atualizados nesta reconciliação.
- **Registered overrides:** 0.
- **Feedback:** a verificação do facilitador reproduziu os 4 testes de integração e os 2 cenários exatos do CI Helm (smoke 7 recursos; full prod 12 — CronJob nos dois).

## Process learnings

- A dança da DEFAULT (LOCK ACCESS EXCLUSIVE → staging → CREATE PARTITION → reinsert) com guarda de contagens e rollback em qualquer passo transforma uma operação de DDL arriscada em rotina idempotente e testável — o teste de migração da DEFAULT com ids preservados (`OVERRIDING SYSTEM VALUE`) é o item mais valioso da rodada.
- Arquivo novo (`partitions_repo.go`) em vez de editar a região de stubs de `usage_repo.go` eliminou o conflito de merge com a rodada paralela — a única colisão foi o bloco de flags do CLI.
- Divergências da referência descobertas por teste/manifesto (`pg_inherits` × `pg_partition_tree`; `/aipp` fora do PATH do distroless; imagem via helper `ai-pool.image.migration` imune a `preserveImage`) foram declaradas em `deviations.md`, nunca silenciadas.
- Edge operacional conhecido e rastreado: INSERT roteado para a DEFAULT durante a dança pode pousar órfão após o commit (sem perda) — issue #84.
