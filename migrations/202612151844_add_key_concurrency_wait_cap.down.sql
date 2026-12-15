-- Reverso de 202612151844_add_key_concurrency_wait_cap (DOWN).
-- Remove o teto de espera por vaga por chave; todas as chaves voltam ao teto
-- global (AIPP_KEY_WAIT_CAP). O CHECK da coluna vai junto (restrição de coluna).

ALTER TABLE provider_keys
    DROP COLUMN concurrency_wait_cap_ms;
