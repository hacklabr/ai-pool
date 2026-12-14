-- Chave sem plano de código ativo (#60): novo motivo de desativação
-- `no_plan`, gravado quando a leitura da API de uso do provedor diz que a
-- conta não tem plano de coding (Z.ai: envelope code 500 + "…coding plan";
-- Kimi: corpo vazio). É uma desativação do sistema SEM retorno agendado
-- (disabled_until NULL): a chave só volta quando uma leitura normal do plano
-- chega, ou por reativação manual/teste — ambos protegidos pela mesma leitura.
--
-- O CHECK de disabled_reason nasceu sem nome (restrição de coluna do schema
-- inicial), logo o PostgreSQL o batizou de provider_keys_disabled_reason_check.
-- Aqui ele é recriado com nome explícito e a lista completa, para a próxima
-- ampliação não depender do nome gerado. Rollout: pods antigos nunca escrevem
-- `no_plan`, então o CHECK ampliado aceita tudo o que eles gravam. Reversível:
-- o down primeiro reclassifica as linhas no_plan como auth_failed e só então
-- restaura o CHECK anterior (ver 202612141400_add_key_disabled_reason_no_plan.down.sql).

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
