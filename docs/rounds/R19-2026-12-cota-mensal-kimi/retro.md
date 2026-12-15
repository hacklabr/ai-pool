# Retro of round R19 — Cota mensal da assinatura Kimi

> Preenchida na reconciliação de 2026-12-15 (modo direto, Minimal). Rodada em
> paralelo ao fechamento da R18, com arquivos disjuntos.

## Sinais da rodada
- **Lacunas de especificação:** 0 — a pesquisa factual antes do desenho mostrou
  que a API de uso do Kimi não expõe a cota mensal, e o desenho ancorou o caso
  na data de renovação do plano em vez de "ler a cota mensal".
- **Novos requisitos descobertos na etapa 3:** 0.
- **Inviabilidades tardias:** 0.
- **Contradições de documentação (`doc-bug`):** 0.
- **Overrides registrados:** 0.
- **Feedback:** 0.

## Aprendizados de processo
1. **Pesquisa antes do desenho valeu a rodada:** um subagente de pesquisa
   (somente leitura) levantou, em paralelo à implementação da #67, os fatos que
   mudaram o desenho da #72 (API não expõe a mensal; `plan_renewal_date` já
   existia e ninguém usava; textos reais semanal/5h não classificados). O
   desenho saiu com 7 decisões verificáveis em vez de suposições.
2. **Testes de integração fixam a versão da última migration e quebram a cada
   migration nova** (`TestRunMigrations_AppliesSchema`,
   `TestMigration_NoPlan_DisabledReason`) — derivar a versão esperada do
   `embed.FS` em vez de escrever o número; `TestInvitationRepo_Accept*` falha
   em FK. Candidato a issue própria (só testes).
3. **`scripts/migrate.sh new` exige `DATABASE_URL` mesmo para criar o
   esqueleto** — atrito pequeno, candidata a correção.
4. **Rodadas em paralelo funcionam com arquivos disjuntos**, mas o ramo de
   documentação da rodada nova parte da `main` do momento da triagem: rebasar
   sobre a `main` antes de editar os documentos vivos (evitou conflito em
   RF-03/RF-05, que a R18 também editou).
5. **Captura rápida (stage-0) → triagem no mesmo dia** funcionou: a #72 nasceu
   de um achado da R18, foi capturada com o rascunho curado, e entrou como
   Minimal com uma única pergunta de descoberta (a âncora do mensal).
