-- Reverte 202612151942_extend_key_disabled_reason_quota_monthly.up.sql.
-- Antes de restaurar o CHECK anterior, as linhas com o motivo quota_monthly
-- (que ele não aceita) são reclassificadas como quota_exceeded: a chave segue
-- fora do pool até a data agendada (a renovação do plano), só muda o rótulo
-- exibido — e volta a ser corrigível pela leitura da cota, como antes da #72.
UPDATE provider_keys SET disabled_reason = 'quota_exceeded' WHERE disabled_reason = 'quota_monthly';
ALTER TABLE provider_keys DROP CONSTRAINT provider_keys_disabled_reason_check;
ALTER TABLE provider_keys
    ADD CONSTRAINT provider_keys_disabled_reason_check CHECK (
        disabled_reason IS NULL
        OR disabled_reason IN ('manual','quota_exceeded','rate_limited',
                               'error_threshold','auth_failed','parse_failed_retry',
                               'no_plan')
    );
COMMENT ON CONSTRAINT provider_keys_disabled_reason_check ON provider_keys IS
    'Motivos de desativação aceitos. no_plan (#60): conta sem plano de código ativo no provedor; sem data de retorno agendada.';
