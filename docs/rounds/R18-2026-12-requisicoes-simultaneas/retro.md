# Retro of round R18 — Requisições simultâneas

> Preenchida na reconciliação de 2026-12-15 (modo direto). Termômetro das
> etapas anteriores e matéria-prima da consolidação entre rodadas (que segue
> no roadmap — este registro já está pronto para ela).

## Sinais da rodada
- **Lacunas de especificação:** 2 — (a) o desenho assumiu que `usage_logs`
  recebe as tentativas recusadas ("o resto do caminho de registro não muda"),
  mas o proxy só registra a resposta entregue (invariante da #43) — desvio 2,
  descoberto na implementação da #66; (b) a evidência de produção da triagem
  ("5 erros = limite de requisições simultâneas") era a hipótese do humano; a
  reprodução local com o dump mostrou, para a mesma chave, a recusa de **cota
  mensal da assinatura** — caso distinto, que virou a #72 (R19).
- **Novos requisitos descobertos na etapa 3:** 1 — cota mensal da assinatura
  Kimi fora da leitura (#72, capturada em 2026-12-15 e triada Minimal).
- **Inviabilidades tardias:** 0.
- **Contradições de documentação (`doc-bug`):** 1, fora da rodada — a #64
  (R17) estava fechada com os commits **só no checkout local** (merge
  `768e7bf` nunca enviado); a `origin/main` e a v0.15.0 não continham a
  correção. Corrigido no mesmo dia: PR #71 + tag v0.15.1. Nenhum doc-bug
  aberto porque a correção foi direto na entrega.
- **Overrides registrados:** 1 — variante Minimal → Condensed (decisão da
  triagem de 2026-12-14, registro regularizado em 2026-12-15).
- **Feedback:** 0.

## Aprendizados de processo
1. **Reconciliação tem de conferir a entrega contra a `origin/main`, não contra
   o checkout local.** O gate da R17 passou porque os artefatos "existiam no
   repositório" — o repositório local. Proposta: ao verificar o gate, ler o
   merge de cada tarefa fechada em `origin/main` (`gh pr view --json
   mergeCommit`), não só a pasta da rodada.
2. **Critério de aceite que nomeia um destino de dados exige ler o caminho de
   escrita desse destino no desenho.** "A recusa aparece em `usage_logs`"
   estava errado de origem; uma leitura de `server.go`/`wrapper.go` na etapa
   de Engenharia teria evitado o desvio 2.
3. **Hipótese de erro do provedor se valida pela auditoria.** A triagem de uma
   demanda sobre erros de provedor deve ler o `error_message` sanitizado do
   `audit_log` da chave afetada (em produção ou no dump) antes de fixar a
   causa — teria mostrado o caso mensal junto com o de concorrência.
4. **Triagem em modo direto classificou Condensed sem registrar o override.**
   Achado para o caderno do plugin (candidato a F-number): o kernel diz que o
   modo direto atende apenas Minimal; a divergência precisa nascer registrada.
5. **Ajuste "release primeiro" funcionou:** #66 sozinha → v0.15.0 no mesmo
   dia; e foi olhando a `origin/main` para a release que a #64 faltante
   apareceu.
6. **Brief do especialista errou o idioma dos comentários** (dizia EN; a
   convenção do repositório, `code-style.md`, é PT-BR). Corrigir o brief padrão
   deste repositório.
7. **Dívidas operacionais recorrentes, a capturar:** token do Rancher
   expirando e quebrando o `deploy-prod` (segunda vez — runbook sem
   procedimento de renovação; secrets de DEV vazios desde a R11);
   `migrate_integration_test.go:57` com versão fixada (falha em banco real,
   fora do `ci-local`); 429 "too many requests"/"engine overloaded" do Kimi
   ainda tratados como cota; recusa de concorrência sem linha em `usage_logs`
   (decisão de produto pendente).
