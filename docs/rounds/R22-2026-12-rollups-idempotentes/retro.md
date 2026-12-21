# Retro of round R22 — Rollups idempotentes

## Round signals
- **Specification gaps:** 0. O desenho aprovado em sessão cobriu semântica de substituição, guarda de lacuna, rebuild e fora-de-escopo.
- **New requirements discovered in Stage 3:** 0. O CLI `--rebuild-rollups` (AC4) já fazia parte do desenho aprovado.
- **Late infeasibilities:** 0. A avaliação técnica anterior à implementação se manteve válida.
- **Documentation contradictions (`doc-bug`):** 0 novas issues. As contradições previstas (`architecture.md` L342/L355, ADR-0013, `COMMENT ON TABLE` da migration) foram declaradas em `deviations.md` D1 e tratadas nesta reconciliação (architecture.md editado; ADR-0021 registrado; migration intocada — regra inviolável).
- **Registered overrides:** 0.
- **Feedback:** evidência AC4 coletada na verificação com o dump local (168× → 1:1, 0 horas divergentes); execução em produção pende janela de manutenção (comando exato em `deviations.md` D2).

## Process learnings

- O comentário do código afirmava uma propriedade (idempotência) que a implementação não tinha — e nenhum teste exercitava a afirmação. O teste "rodar 2× e comparar" virou guarda permanente do contrato, não verificação pontual.
- Arquivo compartilhado entre rodadas paralelas não foi problema quando o desenho separou código novo em arquivo próprio (`rollup_rebuild.go`); o único conflito de rebase ficou no bloco de flags do CLI, resolvido mantendo ambos os modos.
- A primeira execução completa da suíte de integração (`-tags integration`) expôs 4 falhas pré-existentes e uma constraint de harness (`DROP SCHEMA public CASCADE` em paralelo) — capturadas na issue #83, fora do escopo da rodada.
