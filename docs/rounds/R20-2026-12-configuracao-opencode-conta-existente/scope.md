# Scope of round R20 — Configuração do OpenCode a partir de conta existente

## Variant
minimal — executado em modo direto (uma sessão) por decisão do humano;
issue única #79, born from free text (triagem em 2026-12-17). Decisão de
produto registrada na triagem: quando já existe token ativo `opencode`, o
script pergunta no terminal entre revogar+recriar e criar sufixo
(`opencode-2`); Enter = sufixo (default seguro). Dedup pré-criação: sem
duplicatas (issues #29/#32 são do `update-models.sh`, fluxo distinto).

## Contexto

Quem já tem conta no pool (criada por convite) e precisa reconfigurar o
cliente — máquina nova, sistema reinstalado, config perdido — não tem caminho
simples: precisa logar na UI, criar um token em "Meus Tokens", copiar o
segredo e editar o `opencode.json` na mão. O script de convite (RF-06) não
serve para isso: ele sempre cria um usuário novo. O achado que molda o design:
o segredo de um token nunca é persistido (só o HMAC — `internal/adapters/
httpserver/admin/tokens.go`), então "usar o token existente" é impossível por
construção; a recuperação do segredo só existe na máquina onde o token nasceu.

## Requirements introduced

- **RF-23 — Script de configuração do cliente a partir de conta existente:**
  rota pública `GET /setup/configure-opencode.sh` (admin mux, junto de
  `/invite/{token}` e `/setup/update-models.sh`) servindo script bash
  (`curl | bash`) com `set -euo pipefail`, exigindo `jq`; nenhum segredo
  interpolado no script. O script pede usuário e senha no terminal (leitura
  via `/dev/tty`), faz login em `POST /web/login` com cookie jar (até 3
  tentativas; CSRF extraído do `csrf_token` da resposta), lista os tokens do
  usuário (`GET /api/web/me/tokens`) e garante um token ativo para o OpenCode:
  sem `opencode` ativo → cria com nome `opencode`; com `opencode` ativo →
  pergunta no terminal entre revogar+recriar (`DELETE /api/web/me/tokens/{id}`)
  e criar sufixo (`opencode-2`, `opencode-3`, …; Enter = sufixo). Token só
  conta como existente se **ativo** (revogado não impede recriar o nome). Em
  seguida busca o catálogo (`GET /api/models?format=opencode` ou
  `?format=opencode-v2`) com o fail-safe do RF-13 (rejeita lista OpenAI/vazia),
  decide o layout V1/V2 pela versão do OpenCode instalado (major ≥ 2 **e**
  payload V2 válido → V2; caso contrário V1 — mesma regra do convite,
  ADR-0018), faz backup prévio do config quando existir, grava o provider
  `llm-pool` (mesma escrita jq do convite) e faz logout ao terminar. A senha
  nunca é ecoada nem logada; cookie jar temporário destruído no fim.

## Requirements changed

- (nenhum) — RF-06 e RF-13 permanecem intactos; RF-23 é aditivo e reusa
  endpoints existentes sem modificá-los.

## Requirements discontinued

- (nenhum)

## Out of scope for this round

- MiMo-Code no novo script (continua via convite; rodada futura se demandado).
- Alterações em endpoints existentes, migrations, dependências novas.
- MFA/OAuth no fluxo de login do script.
- Recuperação do segredo de token existente (impossível por desenho de
  segurança — HMAC-only).

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #79 | Rota + script + testes + docs (README, PRD RF-23, jornadas, CHANGELOG) | worktree próprio `feat/r20-setup-configure-opencode` |

Cobertura requisito × issue: RF-23 (novo) → #79. Reconciliação conduzida pelo
facilitador na mesma sessão, nesta branch (código + pasta da rodada juntos),
PR único para a `main`.

## Critérios de aceite (observáveis, verificáveis por terceiro)

1. Com credenciais válidas e **sem** token `opencode` ativo: cria o token
   `opencode` e grava o provider no `opencode.json` (V1 ou V2 conforme a
   versão instalada) com catálogo válido.
2. Com token `opencode` **ativo** existente: o script pergunta; opção 2
   (Enter) cria `opencode-2` sem tocar no existente; opção 1 revoga o antigo
   pelo id correto e cria um novo `opencode`.
3. Credenciais inválidas: até 3 tentativas com mensagem clara; a senha nunca
   é ecoada nem logada.
4. Resposta de modelos inesperada (lista OpenAI, vazia): aborta **sem
   alterar** o config.
5. Script renderizado passa em `bash -n`; testes cobrem conteúdo essencial +
   handler público 200; `make ci-local` verde.
6. Docs atualizadas (README, PRD RF-23, jornadas, CHANGELOG) sem contradição
   com o código.
