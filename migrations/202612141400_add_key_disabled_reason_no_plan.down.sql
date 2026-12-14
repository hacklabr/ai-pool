-- Reverte 202612141400_add_key_disabled_reason_no_plan.up.sql.
-- Antes de restaurar o CHECK anterior, as linhas com o motivo no_plan (que
-- ele não aceita) são reclassificadas como auth_failed: a chave segue fora do
-- pool (auto_disabled, disabled_until NULL), só muda o rótulo exibido.
UPDATE provider_keys SET disabled_reason = 'auth_failed' WHERE disabled_reason = 'no_plan';
ALTER TABLE provider_keys DROP CONSTRAINT provider_keys_disabled_reason_check;
ALTER TABLE provider_keys
    ADD CONSTRAINT provider_keys_disabled_reason_check CHECK (
        disabled_reason IS NULL
        OR disabled_reason IN ('manual','quota_exceeded','rate_limited',
                               'error_threshold','auth_failed','parse_failed_retry')
    );
