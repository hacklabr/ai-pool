-- Teto de espera por vaga, por chave (RF-21, issue #67, ADR-0020): quanto
-- tempo uma requisição espera a chave ocupada (recusa de concorrência do
-- provedor) liberar antes de receber a recusa original do provedor. NULL =
-- teto global (AIPP_KEY_WAIT_CAP, 5 min). Em milissegundos para casar com as
-- durações da config (Go duration); a UI edita em minutos.
--
-- Rollout (ADR-0006): coluna nullable sem default — pods antigos ignoram a
-- coluna e gravam chaves com NULL (teto global), que os novos já entendem.
-- Reversível: o down só remove a coluna (nenhum dado além do teto é perdido).

ALTER TABLE provider_keys
    ADD COLUMN concurrency_wait_cap_ms INTEGER NULL CHECK (concurrency_wait_cap_ms > 0);

COMMENT ON COLUMN provider_keys.concurrency_wait_cap_ms IS
    'Teto de espera por vaga da chave em milissegundos (RF-21, #67): quanto tempo uma requisição espera a chave ocupada liberar antes de receber a recusa original do provedor. NULL = teto global (AIPP_KEY_WAIT_CAP).';
