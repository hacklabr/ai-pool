# Scope of round R19 — Cota mensal da assinatura Kimi

## Variant
minimal — executado em modo direto (uma sessão) por decisão do humano;
issue única #72 (capturada em 2026-12-15 durante a R18 e triada no mesmo dia),
em paralelo ao fechamento da R18 (arquivos disjuntos — verificado).

## Contexto

Uma chave Kimi cuja cota **mensal da assinatura** está esgotada é recusada pelo
provedor com 429 "monthly usage limit for this billing cycle" — mas a API de
uso só expõe as janelas 5h e 7d (as respostas reais das contas do pool, amostras
de 2026-12-14, não trazem `limit_month_total`; a documentação oficial confirma
que a mensal só aparece na página de assinatura). Sem essa leitura, o pool
trata a recusa às cegas: o teste de chaves marca `quota_exceeded` com 1 h de
fallback; no roteamento, cinco recusas viram `parse_failed_retry` com espera
progressiva 1 min → 24 h; o poller e a correção de data (que só olham 5h/7d,
livres) devolvem a chave antes da hora. Bug vizinho: os textos reais das janelas
semanal ("weekly (7-day) usage limit") e de 5h ("5-hour usage limit") do Kimi
não casam com as regras de `classifyKimi` (que procura "billing cycle" e "usage
limit for this period") — viram `other`/`rate_limit` em vez de
`weekly`/`window_5h` e `quota`.

## Requirements introduced
<!-- Minimal: nenhum RF novo — a regra do mensal é uma alteração dos RFs existentes. -->
- (nenhum)

## Requirements changed
- RF-03 — **before:** a data de desbloqueio vem do parse da mensagem, da
  leitura da cota (RF-15/RF-17) ou da espera progressiva; recusa mensal do Kimi
  cai na espera progressiva. **now:** recusa identificada como **cota mensal da
  assinatura** (texto "monthly usage limit") em chave com **data de renovação do
  plano** (`plan_renewal_date`) preenchida desativa a chave com motivo próprio
  `quota_monthly` e `disabled_until` = próxima data de renovação; auditoria com
  `limit_layer: monthly` e `disabled_until_source: plan_renewal`. Sem a data,
  o comportamento anterior é mantido e a chave recebe a dica de que falta a
  data de renovação. Também passa a classificar os textos reais das janelas
  semanal e 5h do Kimi.
- RF-15 — **before:** toda desativação por `quota_exceeded` é candidata à
  correção pela leitura. **now:** motivo `quota_monthly` não é corrigido pela
  leitura (a leitura não enxerga a mensal) — a data de renovação prevalece.
- RF-17 — **before:** chave `auto_disabled` por `quota_exceeded` cuja leitura não
  mostra janela esgotada tem a data movida para agora. **now:** motivo
  `quota_monthly` não é ajustado pelo poller (nem para agora, nem para a
  renovação lida); a conversão para `no_plan` (RF-18) continua valendo também
  para ela.
- RF-05 — **before:** cartão mostra motivo em PT-BR e a data de retorno.
  **now:** motivo `quota_monthly` com rótulo próprio ("cota mensal da assinatura
  esgotada"), data de retorno = renovação do plano, e aviso "sem data de
  renovação do plano — não é possível calcular o retorno" quando a última
  recusa foi mensal e a data não está preenchida.

## Requirements discontinued
- (nenhum)

## Out of scope for this round
- Ler a cota mensal pela API de uso (não exposta pelas contas do pool).
- Exigir a data de renovação no cadastro/edição de chave Kimi (alternativa
  descartada pelo humano em 2026-12-15).
- Mudar o limiar de 5 erros em 2 min ou a espera progressiva para os demais
  motivos.
- Outros provedores além do Kimi Code; alertas e notificações.
- Qualquer mudança no roteamento da R18 (#67) — arquivos disjuntos.

## Estrutura de execução

| Issue | Entrega | Paralelismo |
|---|---|---|
| #72 | Caso mensal ancorado na renovação do plano; classificação semanal/5h; aviso no cartão | em paralelo ao fechamento da R18; worktree próprio |

Cobertura requisito × issue: RF-03/RF-15/RF-17/RF-05 (alterados) → #72.
Documentação da rodada (pasta, PRD vivo, jornadas, arquitetura) no ramo
`docs/r19-cota-mensal-kimi`, que entra na `main` na reconciliação, depois da
#72. Reconciliação conduzida pelo facilitador na mesma sessão.

## Critérios de aceite (observáveis, verificáveis por terceiro)
1. Kimi 429 "monthly usage limit" em chave com `plan_renewal_date`: teste de
   chaves e roteamento desativam com motivo `quota_monthly` e `disabled_until` =
   próxima renovação (futura); auditoria com `limit_layer: monthly` e
   `disabled_until_source: plan_renewal`.
2. Enquanto essa data for futura, poller (RF-17) e correção de data (RF-15) não
   devolvem a chave (testes); o agendador a devolve na data.
3. Sem `plan_renewal_date`: comportamento anterior preservado (teste: 1 h;
   roteamento: espera progressiva) e o cartão exibe o aviso quando a última
   recusa foi mensal.
4. "weekly (7-day) usage limit" → `weekly`/`quota`; "5-hour usage limit" →
   `window_5h`/`quota`; com a janela esgotada na leitura, a correção de data
   ajusta para a renovação real (teste).
5. Demais motivos (cota 5h/7d lida, auth, 5xx, concorrência) inalterados;
   testes existentes passam; `make ci-local` OK; `CHANGELOG`.
