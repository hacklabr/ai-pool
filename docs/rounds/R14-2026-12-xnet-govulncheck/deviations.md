# Deviations — R14 (issue #45)

1. **Escopo ampliado: bump do Go 1.26.11 → 1.26.12 (go.mod + Dockerfile).**
   Motivo: o gate com toolchain do go.mod mostrou que GO-2026-7051, GO-2026-7052,
   GO-2026-7049, GO-2026-7039 (mime/multipart) e GO-2026-7037 também afetam a
   stdlib (`Fixed in: go1.26.12`). Só o bump do x/net deixaria a imagem de
   produção vulnerável. Declarado no ato e no comentário de veredito da #45.
   Precedente: d769e78 (bump Go 1.26.11 por vulns de stdlib).
2. **Transitivos além do x/net** (previsto no critério de aceite, reportado):
   x/crypto v0.58.0→v0.60.0, x/sys v0.49.0→v0.50.0, x/text v0.43.0→v0.44.0,
   x/sync v0.24.0→v0.25.0 — exigências do x/net v0.64.0 (MVS), sem escolha
   manual. Bônus: GO-2026-5932 (x/crypto) também deixou de aparecer.
3. **Gate executado com `GOTOOLCHAIN=go1.26.12`** em vez de `make ci-local` puro:
   o gosec v2.27.1 não lê export data v5 do go1.27 do PATH (análise degradada,
   exit 1). Nenhum check desativado — com o toolchain do go.mod a análise é
   completa. O critério "PR com só go.mod/go.sum" ficou com desvio declarado
   (Dockerfile + scope.md da rodada).
4. **Merge local na `main` pelo ops** (autorização explícita do humano,
   2026-12-14), em vez de merge pelo GitHub: PR #51 consta MERGED.
