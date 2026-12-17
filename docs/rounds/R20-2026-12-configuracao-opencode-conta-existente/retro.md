# Retro of round R20 — Configuração do OpenCode a partir de conta existente

> Preenchida na reconciliação de 2026-12-17 (modo direto, Minimal, issue única
> #79, born from free text). Humano optou por entrega sem consultas
> intermediárias ("siga até entregar"); única decisão de produto coletada na
> triagem (evento A: 1 pergunta, 0 deriváveis deixados de perguntar).

## Sinais da rodada
- **Lacunas de especificação:** 1, resolvida na triagem — o pedido original
  ("se tiver um token chamado opencode, usa ela") era inviável por construção
  (segredo de token é HMAC-only, nunca persistido). Virou decisão de produto:
  prompt interativo revogar+recriar × sufixo, Enter = sufixo.
- **Novos requisitos descobertos na etapa 3:** 0.
- **Inviabilidades tardias:** 0.
- **Contradições de documentação (`doc-bug`):** 0.
- **Overrides registrados:** 0.
- **Feedback:** 0 (humano não acompanhou as fases intermediárias por escolha).

## Aprendizados de processo
1. **Leitura de baseline na triagem matou o desenho morto antes de nascer:**
   verificar `tokens.go` antes de desenhar mostrou que "usar o token
   existente" é impossível (só HMAC no banco) — a impossibilidade virou a
   decisão central da rodada em vez de um achado tardio de implementação.
2. **Smoke E2E de script `curl|bash` contra mock fiel dos handlers** (cookies
   de sessão, CSRF double-submit, semântica ativo/revogado, `?format=` V1/V2)
   cobriu o que os testes de renderização + `bash -n` não conseguem: 4
   cenários, 22 checks, incluindo fallback V2→V1 e migração de config legado.
   Padrão que vale repetir nos próximos scripts públicos — candidato a skill
   (formato em `.agents/skills/exemplo-skill/`), se aprovada.
3. **A escrita jq do provider agora existe em 3 variantes** (`invite.go` com
   fidelidade legado; `update_models.go` higienizado — limpa `.provider: {}`
   e garante `$schema`; `configure_opencode.go` byte-fiel ao convite). Risco
   de drift entre elas é real e já visível (deviation 1). Candidato a issue de
   limpeza: unificar os blocos jq (extrair para template compartilhado ou
   alinhar os três). Não criada nesta rodada — exigiria aprovação de escopo.
4. **Roteamento `/setup/` já era prefixo no `main.go`** — scripts públicos
   novos no namespace `/setup/*.sh` não exigem mudança de wiring, só de rota
   no admin mux. Barreira de entrada baixa confirmada para o próximo script.
5. **Renuberação de jornadas (1c→1d) sem referências quebradas:** grep antes
   de renumerar confirmou que não havia referências internas a "1c" fora do
   próprio título — custo zero quando verificado antes, não depois.

## Estado de saída
- PR único para a `main` (código + docs + pasta da rodada), referenciando #79
  com "Closes #79"; worktree `feat/r20-setup-configure-opencode` mantido até o
  merge.
