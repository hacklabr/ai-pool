# Retrospective — R28

## What worked

- O print de produção e a documentação pública da Kimi permitiram separar placeholder de plano novo e contador zerado incorretamente.
- A issue MoonshotAI/kimi-code#3908 forneceu payloads reais com contadores contraditórios e resets equivalentes.
- Os testes foram criados antes do patch e reproduziram zero em 5h/semanal e placeholder semanal indevido.
- A reconciliação exige mesma identidade temporal, preserva zero válido e não mistura percentual/reset de fontes diferentes.
- A revisão de código cobriu também múltiplas representações legadas da semanal.

## Signals

- A R27 recuperou a semanal híbrida, mas a precedência absoluta do formato novo ainda deixava o bug upstream de ratio zero prevalecer.
- Nenhum desvio de escopo, endpoint, schema ou ADR novo.

## Residual limitations

- A correção depende dos contadores legados e resets fornecidos pela própria API; se o provedor omitir ambos, a interface continua mostrando ausência em vez de inventar consumo.
- Nenhuma credencial real foi usada nos testes.
