# Scope of round R17 — Chave sem plano de código sem data de reativação

## Variant
minimal

## Contexto
Defeito visto em produção logo após a atualização de 2026-12-14: o cartão de uma
chave cuja conta não tem plano de código ativo mostrava, ao mesmo tempo, "sem
plano de código ativo no provedor" e "volta em …", com a data agendada pela
lógica antiga. Pela regra da #60 (RF-18), chave sem plano não tem data de
reativação. A data vinha do banco e o bloco de cota era o único a saber da
leitura atual.

## Requirements introduced
- (nenhum)

## Requirements changed
- (nenhum)

## Requirements discontinued
- (nenhum)

## Restaura
- **RF-18** — "sem data de reativação" vale também para o que a tela mostra:
  enquanto a última leitura da chave for "sem plano", o cartão não exibe data
  de retorno.

## Out of scope for this round
- Mudar o limiar de conversão do poller, a regra de afinidade ou a seleção de chave.
- Persistir histórico de leituras.
- A causa operacional de uma conversão que falhe em produção (por exemplo,
  migration não aplicada).
