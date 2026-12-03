# ADR-0018 — Schema OpenCode V2 no catálogo e nos scripts de setup

**Status:** aceito

**Contexto:** o OpenCode V2 mudou o formato de configuração de providers e
modelos. No V1: `provider` (singular) com `npm`/`options`, e modelos com
`modalities`, `reasoning` solto e `variants` como objeto indexado pelo effort
com `options`. No V2: `providers` (plural) com `package`/`settings`, e modelos
com `capabilities` (tools/input/output/reasoning) e `variants` como **array**
de `{id, settings}`.

O pool emitia apenas o schema V1 (`GET /v1/models?format=opencode`, aceite de
convite) e os scripts liam/gravavam apenas caminhos V1. Consequências
observadas em produção (2026-12-01, OpenCode v2.4.2):

1. `update-models.sh` abortava com "provider não configurado" em configs
   migrados para o layout V2 (procurava `provider/options` em vez de
   `providers/settings`).
2. Aplicando o payload V1 manualmente num bloco `providers` (V2), o OpenCode
   **descartava o provider inteiro** — log `configuration normalization
   diagnostic ... path=$.providers.llm-pool kind=invalid action="skipped
   malformed recognized value"` — fazendo o provider sumir do seletor e todas
   as sessões nele falharem com `Model unavailable`.

Alternativas consideradas: (a) migrar tudo para V2 e abandonar V1 — quebraria
clientes V1 e instalações antigas do MiMo-Code; (b) confiar só na normalização
automática do V2 sobre configs V1 — não cobre configs já migrados para o
layout nativo nem o caso (2) acima; (c) V2-first com V1 preservado (escolhida).

**Decisão:** vamos suportar os dois schemas, com escolha determinística por
cliente, sem misturar formatos no mesmo bloco:

- `modelcatalog.OpenCodeModelsMapV2` serializa o catálogo no schema V2:
  `capabilities.tools/input/output` (multimodal),
  `capabilities.reasoning.supported` + `variants` array `{id, settings:
  {reasoningEffort}}` (ADR-0017), e o mesmo `limit` sempre completo com os
  defaults da issue #29. `OpenCodeModelsMap` (V1) permanece inalterado.
- `GET /v1/models?format=opencode-v2` serve o mapa V2; `?format=opencode`
  continua servindo V1. O aceite de convite retorna **os dois** mapas
  (`models` e `models_v2`) — campo aditivo, retrocompatível.
- O instalador do convite detecta o major do `opencode --version`: major ≥ 2
  com `models_v2` presente → grava layout V2 nativo (`providers`/`settings`/
  `package: @opencode/ai/providers/openai-compatible`, `$schema` em arquivo
  novo) e **remove a entrada V1 legada** do mesmo provider; caso contrário
  (V1, versão indetectável ou servidor antigo sem `models_v2`) → layout V1,
  que o OpenCode V2 normaliza na leitura. MiMo-Code permanece sempre V1.
- O `update-models.sh` detecta o layout **pelo próprio arquivo** (V2 tem
  precedência), lê as credenciais do caminho correspondente, chama o `format`
  correspondente e só grava após validar que o payload é um mapa de modelos
  não-vazio — rejeita a lista OpenAI `{"object":"list"}` de servidores sem
  suporte ao format pedido (fail-safe: nunca produzir config inválido).
- **Migração V1→V2 pelo próprio update-models.sh:** config em layout V1 com
  OpenCode V2 instalado (major ≥ 2 via `opencode --version`) tem o provider
  migrado para o layout nativo V2 — TODAS as `options` viram `settings`
  (preserva apiKey/baseURL e customizações como `headerTimeout`), `npm` →
  `package` nativo V2, modelos já no schema V2, entrada V1 removida (bloco
  `provider` removido se esvaziar) e `$schema` garantido. Se o pool não
  suportar `opencode-v2`, o script faz **fallback para o fluxo V1 sem
  migrar** (atualizar os modelos é o objetivo principal); OpenCode V1 ou
  versão indetectável → layout V1 mantido. Ou seja: após o deploy, usuários
  com config antiga que rodarem o comando de atualização ficam
  automaticamente no layout V2 válido — sem edição manual.

**Consequências:**
- Positivas: clientes V2 (layout nativo ou migrado) voltam a instalar/atualizar
  sem intervenção manual; clientes V1 e MiMo-Code inalterados; combinações
  cliente×servidor novos/velhos cobertas por fallback seguro; fail-safe evita
  a classe de falha "provider descartado pelo OpenCode".
- Negativas: dois serializadores para manter em `modelcatalog` (regras de
  `limit`/DisplayName/dedup compartilhadas via helpers); scripts bash ficam
  com duas rotas de escrita — mitigado por testes de conteúdo + `bash -n` e
  smoke tests com fixtures V1/V2.
- Quando o V1 deixar de ser usado, basta remover `OpenCodeModelsMap`, o
  `format=opencode` e as rotas V1 dos scripts (decisão futura = ADR novo).

**Evidências:** `internal/adapters/httpserver/modelcatalog/modelcatalog.go`
(`OpenCodeModelsMapV2`, helpers `displayName`/`limitMap`),
`internal/adapters/httpserver/proxy/models.go` (`format=opencode-v2`),
`internal/adapters/httpserver/admin/invite.go` (`models_v2`, `OC_MAJOR`,
`configure_provider <arquivo> <v1|v2>`),
`internal/adapters/httpserver/admin/update_models.go` (detecção de layout +
validação de payload), testes `modelcatalog_test.go`, `models_test.go`,
`invite_test.go`, `update_models_test.go`.
