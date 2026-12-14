# Retrospectiva — rodada R15 (gráficos de uso do admin)

> Registro de processo (fluxo), não de produto. Variante Minimal, modo direto, sessão única em 2026-12-14. Issue #44.

## O que funcionou
- Reprodução com o dump real antes de qualquer hipótese: as três causas (A, B, C) vieram de evidência executada — erro SQL no banco restaurado, JSON inválido no DOM, `ReferenceError` no console. A hipótese inicial (SRI do ECharts) foi descartada em uma checagem de 5 segundos.
- Derive-first: a descoberta não fez nenhuma pergunta de elicitação (evento A: 0/0); o humano conduziu apontando páginas ("utilização por hora", "dashboard") e o briefing foi aprovado com uma edição dele (MTokens) — zero reescrita.
- O especialista reproduziu o bug A com o teste de integração antes de corrigir (vermelho → verde); a verificação do facilitador foi independente (rebuild da imagem + Chrome + `make ci-local` próprio).
- Colisão de rodada (R14 → R15) detectada pela releitura da plataforma antes de gravar a pasta.

## Sinais de processo
- **Requisito novo tardio?** Não: MTokens entrou na descoberta, antes da aprovação do briefing.
- **Descobertas fora do escopo viraram issues com evidência:** #47 (rollups inflados ~50× — o Dashboard mostra números acima do real até lá), #48 (`TouchLastUsedBatch`), #49 (fuso dos buckets diários).
- **Desvios declarados no ato:** 4 (renumeração da rodada; formato do array horário; feedback visual do `errors`; gate gosec local cego). Nenhum apareceu só na reconciliação.
- **Sobreposição de sessões:** três sessões do fluxo ativas no mesmo repo no mesmo dia (#43, #45 e esta) movendo a `main` e reivindicando rodadas — o rebase antes do PR foi necessário e feito. Sinal: relevar `origin/main` imediatamente antes do push.
- **Cookbook do plugin desatualizado:** a receita bruta de GraphQL para mover card (`singleSelectOptionId` como argumento de topo) é rejeitada pela API atual do GitHub; funcionou com `value:{singleSelectOptionId}`. Candidato de correção no cookbook.
- **Tabela P6 × board real:** a tabela de colunas diz "Todo" para o substate inicial; o board usa "Not started". Candidato de ajuste no plugin.
- **Gate local cego:** o `gosec` do PATH pulava todos os pacotes neste toolchain e o `make ci-local` local reportava "Issues: 0" vazio; o binário atualizado (o mesmo que o CI instala) acusou 2 G115 no código novo, corrigidos antes do PR. Sinal: ao citar um gate, conferir se a ferramenta analisou de fato (linhas "skipping SSA analysis").

## Saúde invertida (anti-bypass 11)
- Overrides: 0. Desvios: 4 (três por descoberta de execução, um ambiental; nenhum por decisão de escopo). doc-bug: 0. Plausível em uma rodada Minimal de um dia; registrado para a consolidação.

## Observações de produto que ficaram de fora (não são desvios)
- Sessão expirada em página admin devolve JSON 401 em vez de redirecionar para o login (pequeno defeito de UX, não registrado — decisão do humano).
- O Dashboard continuará com números inflados até a #47.
