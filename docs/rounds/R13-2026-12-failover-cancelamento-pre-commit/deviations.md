# Deviations — R13 (issue #43)

Desvios em relação ao desenho aprovado (comentário de desenho técnico na #43).

1. **Pré-commit: `Close()` sem drenar o body** (o desenho pedia drenar ≤4 KB).
   Motivo: no first-byte/idle timeout a goroutine leitora do `streamSSE` fica
   presa em `Body.Read` e o `http.body` segura o mutex durante a leitura; um
   Read do chain esperaria atrás dela até o overall timeout — exatamente quando
   o failover precisa ser imediato. Evidência do especialista: com drain, 5,01 s
   e a chave 2 nunca tentada; com `Close`, 0,25 s e a chave 2 responde. O
   `errBody` passa a ser `herr.Error()` (a causa do stream), como desenhado.
2. **Arquivo fora da fronteira: `internal/adapters/httpserver/failover/wrapper_test.go`** (novo).
   Motivo: o teste de unidade com `HandleResponse` mockado não pega o deadlock
   acima; o e2e com `streamSSE` real é a guarda de regressão.
3. **`stubFailoverChain` criado em `proxy/server_test.go`** — o briefing
   afirmava que já existia mock de `FailoverExecuter`; não existia.
4. **Fronteira ampliada: `failover/wrapper.go` (produção) e `proxy/usage.go` (doc).**
   Motivo: regressão introduzida pelo próprio fix — o wrapper gravava usage em
   toda tentativa; com failover pré-commit, a tentativa falha gravaria uma linha
   com `status_code=0` antes da linha boa. Agora só registra quando algo foi
   escrito ao cliente (committed): uma requisição = exatamente um registro.
   Contrafactual verificado no teste (sem o guard, 2 registros).
5. **Cancelamento pós-commit também em Debug** — o desenho cobria só
   `!committed`; generalizado para `committed=true` (cliente que sai no meio do
   stream), com teste próprio. `DeadlineExceeded` inalterado.
6. **Nenhum desvio de escopo de produto**: nada em `auto_disable.go`,
   `engine.go`, stores, repositórios, config, migrations, go.mod/go.sum.
