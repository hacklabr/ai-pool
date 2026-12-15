# Retro of round R17 — Chave sem plano de código sem data de reativação

<!-- Preenchida no fechamento (2026-12-14). Class: RECORD. -->

## Round signals

- **Specification gaps:** 1 — o aceite da #60 conferiu "sem data agendada" no
  banco (após duas leituras), mas não cobriu o que o cartão mostra enquanto a
  leitura é "sem plano" e a data ainda existe: a janela entre a primeira e a
  segunda leitura, o interruptor desligado, ou uma conversão que falhe. A
  regra do humano ("chave sem plano não deve ter data de reativação") era de
  apresentação também; os critérios só a testaram no modelo de dados.
- **New requirements discovered in Stage 3:** 0.
- **Late infeasibilities:** 0.
- **Documentation contradictions (`doc-bug`):** 0.
- **Registered overrides:** 0.
- **Feedback:** 1 — captura de produção do humano, meia hora depois do deploy
  da R12: "chaves sem plano coding não deve ter uma data de reativação".

## Process learnings

- **Regra dita como "não deve ter X" se testa na superfície que o usuário vê.**
  O aceite da #60 verificou o estado no banco e a mensagem do bloco de cota,
  mas não o cartão inteiro — onde a data de retorno e o bloco de cota vinham
  de fontes diferentes e podiam se contradizer. Da próxima vez, para regras de
  estado, o critério nomeia a tela: "o cartão não mostra X".
- **Validar também os estados entre transições.** O ambiente local só tinha
  testado o estado estável (chave já convertida). A reprodução da #64 precisou
  montar o estado intermediário — data agendada + leitura "sem plano" +
  conversão desligada —, que é exatamente o que produção mostrou logo após o
  deploy. Cenários "no meio do caminho" (janela entre leituras, interruptor
  desligado, gravação que falha) entram no roteiro de teste das próximas
  rodadas com regra de estado.
- **Um achado de produção ficou em aberto e é operacional:** a conversão para
  "sem plano" não aconteceu em produção na meia hora seguinte ao deploy — o
  suspeito é a migration `202612141400` não ter sido aplicada. A correção desta
  rodada reduz o impacto (a tela não promete data), mas só a conversão apaga a
  data do banco. Até confirmar, a mitigação é desativar manualmente as chaves
  sem plano. Registrado em #64 e no épico #38.
- **O teste do humano logo após o deploy valeu mais do que a conferência
  visual do facilitador:** a captura de produção mostrou em minutos um defeito
  que o ambiente local, sozinho, não teria exposto.
- **Consolidação cross-round:** segue na roadmap; este registro está pronto
  para ela.
