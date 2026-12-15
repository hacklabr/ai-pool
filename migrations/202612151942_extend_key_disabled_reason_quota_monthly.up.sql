-- Cota mensal da assinatura esgotada (#72): novo motivo de desativação
-- `quota_monthly`, gravado quando o provedor recusa com a cota MENSAL do plano
-- esgotada (Kimi: 429 "monthly usage limit for this billing cycle") — a única
-- janela que a API de uso NÃO expõe, por isso detectada só pelo texto do erro.
-- A data de retorno não vem da leitura, e sim da data de renovação do plano
-- (provider_keys.plan_renewal_date): disabled_until = próxima renovação. Com o
-- motivo próprio, o poller (RF-17) e a correção de data (RF-15) — que só
-- enxergam as janelas lidas — sabem para não devolver a chave antes da hora.
--
-- O CHECK provider_keys_disabled_reason_check foi recriado com nome explícito
-- em 202612141400 (no_plan); aqui ele é ampliado mais uma vez, com a lista
-- completa. Rollout: pods antigos nunca escrevem `quota_monthly`, então o CHECK
-- ampliado aceita tudo o que eles gravam. Reversível: o down primeiro
-- reclassifica as linhas quota_monthly como quota_exceeded e só então restaura
-- o CHECK anterior (ver 202612151942_extend_key_disabled_reason_quota_monthly.down.sql).

ALTER TABLE provider_keys DROP CONSTRAINT provider_keys_disabled_reason_check;
ALTER TABLE provider_keys
    ADD CONSTRAINT provider_keys_disabled_reason_check CHECK (
        disabled_reason IS NULL
        OR disabled_reason IN ('manual','quota_exceeded','rate_limited',
                               'error_threshold','auth_failed','parse_failed_retry',
                               'no_plan','quota_monthly')
    );
COMMENT ON CONSTRAINT provider_keys_disabled_reason_check ON provider_keys IS
    'Motivos de desativação aceitos. no_plan (#60): conta sem plano de código ativo no provedor; sem data de retorno agendada. quota_monthly (#72): cota mensal da assinatura esgotada (janela não exposta pela API de uso); disabled_until = próxima renovação do plano.';
