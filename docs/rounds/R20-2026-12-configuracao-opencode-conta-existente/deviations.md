# Deviations of round R20 — Configuração do OpenCode a partir de conta existente

Desvios declarados na implementação e auditados na reconciliação (facilitador,
2026-12-17). Cada entrada com o triplo factual e o doc de referência
atualizado que reflete o comportamento entregue.

## Deviation 1 — Escrita jq do provider fiel ao convite, não ao update-models
- **Planned:** briefing pedia "mesma escrita jq do convite
  (`configure_provider` de `invite.go`)"; o `update_models.go` tem blocos
  equivalentes mais higienizados (limpa `.provider: {}` vazio após migração e
  garante `$schema` no bloco V2 de atualização).
- **Implemented:** `configure_provider` copiado byte-fiel de `invite.go` — o
  bloco de *atualização* V2 não adiciona `$schema` e o `del(.provider[...])`
  pode deixar `.provider: {}` para trás, exatamente como no convite.
- **Reason:** fidelidade ao comportamento já existente era o escopo
  (`scope.md`, RF-23: "grava o provider `llm-pool` com a mesma escrita jq do
  convite"); divergir do convite introduziria duas escritas "canônicas"
  concorrentes nesta rodada.
- **Decision registered at:** reconciliação de 2026-12-17 — **aceito** (não é
  defeito; unificação futura registrada como candidato a issue no
  `retro.md`, aprendizado 3).
- **Reference document updated:** `docs/reference/prd.md` RF-23 ("mesma
  escrita jq do convite (V1 `provider`/`options`/`npm` e V2
  `providers`/`settings`/`package`, preservando o restante do arquivo)") —
  reflete o entregue.

## Deviation 2 — Extração CSRF via `.csrf_token // empty`
- **Planned:** extrair o CSRF do campo `csrf_token` da resposta de login.
- **Implemented:** extração via `jq -r '.csrf_token // empty'`, com aborto
  explícito quando vazio.
- **Reason:** sob `set -u`/`set -o pipefail`, campo ausente vira null e o
  `// empty` normaliza para string vazia, caindo no mesmo caminho de aborto
  da verificação `[ -z "$CSRF" ]` — sem risco de palavra nula do jq.
- **Decision registered at:** reconciliação de 2026-12-17 — **aceito**.
- **Reference document updated:** `docs/reference/prd.md` RF-23 ("O CSRF vem
  do `csrf_token` da resposta do login e viaja como header `X-CSRF-Token`
  nas mutações") — reflete o entregue.

## Deviation 3 — Backup do config só depois do fetch de modelos bem-sucedido
- **Planned:** briefing listava "backup prévio do config" sem fixar a ordem
  em relação ao fetch de modelos.
- **Implemented:** fetch + validação do catálogo primeiro; backup
  (`opencode.json.bak-<timestamp>`) imediatamente antes da escrita, apenas se
  o arquivo existe.
- **Reason:** garante o critério de aceite 4 de forma mais estrita — falha de
  fetch aborta sem tocar no config **e sem gerar backup órfão**; o backup
  continua estritamente anterior à única escrita do config.
- **Decision registered at:** reconciliação de 2026-12-17 — **aceito**.
- **Reference document updated:** `docs/reference/prd.md` RF-23 ("Faz backup
  prévio do config quando existente … e faz logout best-effort ao terminar",
  após o parágrafo do fail-safe que aborta sem alterar) — reflete o entregue.

## Deviation 4 — Logout envia header CSRF em rota pública
- **Planned:** briefing pedia logout best-effort com header CSRF.
- **Implemented:** `POST /web/logout` best-effort (`|| true`) **com** header
  `X-CSRF-Token`, embora a rota não exija CSRF (método público, sem
  middleware de sessão).
- **Reason:** harmless e consistente com o padrão double-submit; se a rota
  passar a exigir sessão+CSRF no futuro, o script já está correto.
- **Decision registered at:** reconciliação de 2026-12-17 — **aceito**.
- **Reference document updated:** `docs/reference/prd.md` RF-23 ("logout
  best-effort (`POST /web/logout`) ao terminar") — reflete o entregue.

## Deviation 5 — Pasta da rodada fora do commit da implementação
- **Planned:** `scope.md` § Estrutura de execução previa código + pasta da
  rodada juntos na branch da rodada; o commit do especialista
  (`feat(admin): script de configuração do OpenCode para conta existente
  (#79)`) continha apenas as entregas de #79, com `docs/rounds/R20-.../`
  untracked.
- **Implemented:** pasta da rodada (`scope.md`, `deviations.md`, `retro.md`)
  commitada na reconciliação, na mesma branch, antes do PR.
- **Reason:** fronteira limpa entre entrega de código do especialista e
  artefatos de processo do facilitador; resolução explícita na reconciliação
  em vez de amendar o commit alheio.
- **Decision registered at:** reconciliação de 2026-12-17 — **resolvido**
  (pasta commitada junto com estes artefatos).
- **Reference document updated:** esta própria pasta
  (`docs/rounds/R20-2026-12-configuracao-opencode-conta-existente/`) na
  branch `feat/r20-setup-configure-opencode`.
