// Package config carrega a configuração do AI Provider Pool.
//
// 12-factor: variáveis de ambiente como fonte primária. Defaults sensatos
// para desenvolvimento local. Beego conf/app.conf é respeitado como camada
// secundária onde aplicável.
//
// Profiles: a distinção dev/prod acontece via env vars (LOG_LEVEL, DB_DSN,
// ENABLE_METRICS). Não há arquivos de profile separados no MVP.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config agrega toda a configuração de runtime da aplicação.
//
// Campos sensíveis (senhas, KEK) NUNCA são logados. O campo KEKPath aponta
// para um arquivo montado readOnly via Secret/ESO (spec §3.3.2).
type Config struct {
	// HTTP
	HTTPAddr          string        // ex.: ":8080"
	ReadTimeout       time.Duration // 0 em produção p/ permitir streaming longo
	ReadHeaderTimeout time.Duration // sempre setado (proteção slowloris)
	WriteTimeout      time.Duration // 0 (streaming SSE dura minutos)
	IdleTimeout       time.Duration

	// Proxy
	UpstreamDialTimeout           time.Duration
	UpstreamTLSHandshakeTimeout   time.Duration
	UpstreamResponseHeaderTimeout time.Duration
	UpstreamOverallTimeout        time.Duration // teto total por request; 0 = sem teto
	UpstreamFirstByteTimeout      time.Duration // tempo até primeiro chunk útil
	UpstreamIdleChunkTimeout      time.Duration // entre chunks (streaming)
	UpstreamMaxIdleConnsPerHost   int
	RequestBodyMaxBytes           int64 // 413 se exceder (defesa DoS)

	// Graceful shutdown
	ShutdownTimeout time.Duration
	PreStopSleep    time.Duration // tempo para o Ingress parar de rotear antes do SIGTERM efetivo

	// Database
	DBDSN             string // postgres://... ou URL completa
	DBMaxConns        int32
	DBMinConns        int32
	DBConnMaxLifetime time.Duration

	// Segredos (paths para arquivos readOnly montados via Secret/ESO)
	KEKPath         string // arquivo com a KEK (master) para envelope encryption
	TokenPepperPath string // arquivo com pepper para HMAC de tokens
	// TokenPepperInline é o pepper via env (dev). Se ambos (path e inline)
	// estiverem setados, o PATH tem precedência. Em prod, exigir path.
	TokenPepperInline string
	// SSRFAllowInsecureHTTP permite http:// em providers.base_url (DEV APENAS).
	// Em prod DEVE ser false. NÃO desativa o IP blocklist.
	SSRFAllowInsecureHTTP bool

	// PublicURL é a URL externa do serviço (ex.: https://ai-pool.exemplo.com).
	// Usada para gerar links de convite e configuração de clientes. Se vazia,
	// fazemos fallback para o Host do request (menos seguro — host header
	// injection). Em produção, configurar explicitamente.
	PublicURL string

	// Observabilidade
	LogLevel  string // debug | info | warn | error
	LogFormat string // json | text

	// Afonia/Rate-limit defaults
	AffinityTTL        time.Duration
	AffinityMaxPerUser int
	RateLimitBurst     int
	RateLimitPerMin    int

	// ModelSyncInterval é o intervalo do job de sincronização do catálogo de
	// modelos (RF-11, ADR-0015). Default 6h; 0 desativa o job periódico
	// (o CLI --sync-models continua disponível).
	ModelSyncInterval time.Duration

	// Escolha de chave pela folga (RF-16): sessão nova prefere a chave com mais
	// folga na leitura fresca da cota real, com o LRU como desempate e plano B;
	// a afinidade de sessão existente não muda. QuotaSelectSkipPct é o
	// percentual usado a partir do qual a chave é tratada como cheia (50..100).
	QuotaSelectEnabled bool    // AIPP_QUOTA_SELECT_ENABLED (default true)
	QuotaSelectSkipPct float64 // AIPP_QUOTA_SELECT_SKIP_PCT (default 100)

	// Subutilização de chaves (issue #20, RF-04): uma chave com plano é
	// "subutilizada" quando o ciclo mensal está acabando E o uso ficou
	// abaixo do threshold. Usados pela página de chaves do admin.
	UnderutilizationThresholdPct    float64 // AIPP_UNDERUTILIZATION_THRESHOLD_PCT (default 30)
	UnderutilizationDaysBeforeReset int     // AIPP_UNDERUTILIZATION_DAYS_BEFORE_RESET (default 2)

	// Desativação antecipada pela cota real (RF-17): intervalo da leitura
	// periódica das chaves (0 desliga a tarefa) e quantas leituras rodam em
	// paralelo por rodada (>= 1 quando a tarefa está ligada).
	QuotaPollInterval    time.Duration // AIPP_QUOTA_POLL_INTERVAL (default 5m; 0 desliga)
	QuotaPollConcurrency int           // AIPP_QUOTA_POLL_CONCURRENCY (default 4)

	// Chave sem plano de código ativo (#60): a leitura periódica tira do pool,
	// SEM retorno agendado, a chave ativa cuja conta não tem plano de coding —
	// na segunda leitura consecutiva. Desligado, o poller não desativa; as
	// proteções de ativação (reativação manual, teste de chave e cadastro) e a
	// devolução quando o plano volta continuam valendo.
	QuotaNoPlanDisable bool // AIPP_QUOTA_NO_PLAN_DISABLE (default true)

	// Leitura da cota real dos planos (RF-14): tempo máximo de cada leitura
	// na API de uso do provedor e idade máxima de uma leitura reaproveitada
	// do painel. Ambos devem ser > 0.
	QuotaReadTimeout time.Duration // AIPP_QUOTA_READ_TIMEOUT (default 8s)
	QuotaSnapshotTTL time.Duration // AIPP_QUOTA_SNAPSHOT_TTL (default 15m)

	// Desbloqueio pela leitura (RF-15): depois de uma desativação por cota, a
	// data de desbloqueio provisória é corrigida em segundo plano pela
	// renovação real lida na API de uso. Desligado, vale só a data provisória.
	QuotaUnlockEnabled bool // AIPP_QUOTA_UNLOCK_ENABLED (default true)

	// Resfriamento por recusa de concorrência (RF-20, issue #66): chave que o
	// provedor recusou por limite de requisições simultâneas fica fora da
	// escolha de sessão nova por este tempo (a afinidade não é afetada). Go
	// duration ("5s"); 0 desliga o resfriamento — a recusa continua sem
	// penalizar a chave.
	ConcurrencyCooldown time.Duration // AIPP_CONCURRENCY_COOLDOWN (default 5s)

	// Fila de espera por vaga (RF-21, issue #67, ADR-0020): com a chave de
	// afinidade ocupada (recusa de concorrência do provedor), a requisição
	// espera a vaga nela em vez de migrar; sessão nova escolhe entre chaves
	// não-ocupadas e, com todas ocupadas, espera na fila do provedor. O teto
	// (por request, limitado pelo tempo total) pode ser por chave
	// (concurrency_wait_cap_ms); ao estourar, o cliente recebe a recusa
	// original do provedor. Desligado, vale só o resfriamento + failover.
	KeyWaitEnabled bool          // AIPP_KEY_WAIT_ENABLED (default true)
	KeyWaitCap     time.Duration // AIPP_KEY_WAIT_CAP (default 5m; deve ser > 0)

	// Manutenção de partições do usage_logs (issue #6, D9/D10):
	// PartitionsMonthsAhead é quantos meses à frente (além do corrente) o
	// ensure pré-cria partições mensais; PartitionsRetentionDays é a janela
	// de retenção (dias) para DROP de partições antigas + purga da DEFAULT.
	// Consumidos por `aipp --partitions-maintain` (CronJob K8s horário).
	PartitionsMonthsAhead   int // AIPP_PARTITIONS_MONTHS_AHEAD (default 2; >= 0)
	PartitionsRetentionDays int // AIPP_PARTITIONS_RETENTION_DAYS (default 90; >= 1)

	// Organização default (multi-tenant ready)
	DefaultOrgID int64

	// Feature flags (preparação ROADMAP)
	EnableMetrics bool // endpoint /metrics (off no MVP, spec §3.5.4)
	DevMode       bool // degradações amigáveis em desenvolvimento
}

// Load carrega a configuração do ambiente. Retorna erro se campos OBRIGATÓRIOS
// estão faltando em modo produção (DevMode=false).
func Load() (*Config, error) {
	c := &Config{
		HTTPAddr:          getenv("HTTP_ADDR", ":8080"),
		ReadTimeout:       getduration("HTTP_READ_TIMEOUT", 60*time.Second),
		ReadHeaderTimeout: getduration("HTTP_READ_HEADER_TIMEOUT", 10*time.Second),
		WriteTimeout:      getduration("HTTP_WRITE_TIMEOUT", 0),
		IdleTimeout:       getduration("HTTP_IDLE_TIMEOUT", 120*time.Second),

		UpstreamDialTimeout:           getduration("UPSTREAM_DIAL_TIMEOUT", 5*time.Second),
		UpstreamTLSHandshakeTimeout:   getduration("UPSTREAM_TLS_HANDSHAKE_TIMEOUT", 5*time.Second),
		UpstreamResponseHeaderTimeout: getduration("UPSTREAM_RESPONSE_HEADER_TIMEOUT", 5*time.Minute),
		UpstreamOverallTimeout:        getduration("UPSTREAM_OVERALL_TIMEOUT", 0),
		UpstreamFirstByteTimeout:      getduration("UPSTREAM_FIRST_BYTE_TIMEOUT", 5*time.Minute),
		UpstreamIdleChunkTimeout:      getduration("UPSTREAM_IDLE_CHUNK_TIMEOUT", 3*time.Minute),
		UpstreamMaxIdleConnsPerHost:   getenvInt("UPSTREAM_MAX_IDLE_CONNS_PER_HOST", 100),
		RequestBodyMaxBytes:           getenvInt64("REQUEST_BODY_MAX_BYTES", 10*1024*1024),

		ShutdownTimeout: getduration("SHUTDOWN_TIMEOUT", 60*time.Second),
		PreStopSleep:    getduration("PRESTOP_SLEEP", 10*time.Second),

		DBDSN:             getenv("DATABASE_URL", getenv("DB_DSN", "")),
		DBMaxConns:        clampInt32(getenvInt("DB_MAX_CONNS", 60)),
		DBMinConns:        clampInt32(getenvInt("DB_MIN_CONNS", 5)),
		DBConnMaxLifetime: getduration("DB_CONN_MAX_LIFETIME", time.Hour),

		KEKPath:           getenv("KEK_PATH", ""),
		TokenPepperPath:   getenv("TOKEN_PEPPER_PATH", ""),
		TokenPepperInline: getenv("AIPP_TOKEN_PEPPER", ""),
		// Em DEV_MODE=true, permitimos http:// para provedores locais por default.
		// Override explícito via SSRF_ALLOW_HTTP=true|false.
		SSRFAllowInsecureHTTP: getbool("SSRF_ALLOW_HTTP", true),

		PublicURL: strings.TrimRight(getenv("AIPP_PUBLIC_URL", ""), "/"),

		LogLevel:  strings.ToLower(getenv("LOG_LEVEL", "info")),
		LogFormat: strings.ToLower(getenv("LOG_FORMAT", "json")),

		AffinityTTL:        getduration("AFFINITY_TTL", 30*time.Minute),
		AffinityMaxPerUser: getenvInt("AFFINITY_MAX_PER_USER", 50),
		RateLimitBurst:     getenvInt("RATE_LIMIT_BURST", 10),
		RateLimitPerMin:    getenvInt("RATE_LIMIT_PER_MIN", 60),

		// Go duration ("6h", "30m"); "0" desativa o job periódico.
		ModelSyncInterval: getduration("AIPP_MODEL_SYNC_INTERVAL", 6*time.Hour),

		QuotaSelectEnabled: getbool("AIPP_QUOTA_SELECT_ENABLED", true),
		QuotaSelectSkipPct: getenvFloat64("AIPP_QUOTA_SELECT_SKIP_PCT", 100),

		UnderutilizationThresholdPct:    getenvFloat64("AIPP_UNDERUTILIZATION_THRESHOLD_PCT", 30),
		UnderutilizationDaysBeforeReset: getenvInt("AIPP_UNDERUTILIZATION_DAYS_BEFORE_RESET", 2),

		// Go duration ("5m"); "0" desliga a leitura periódica.
		QuotaPollInterval:    getduration("AIPP_QUOTA_POLL_INTERVAL", 5*time.Minute),
		QuotaPollConcurrency: getenvInt("AIPP_QUOTA_POLL_CONCURRENCY", 4),

		// Interruptor da desativação automática por "sem plano de código" (#60).
		QuotaNoPlanDisable: getbool("AIPP_QUOTA_NO_PLAN_DISABLE", true),

		// Go duration ("8s", "15m").
		QuotaReadTimeout: getduration("AIPP_QUOTA_READ_TIMEOUT", 8*time.Second),
		QuotaSnapshotTTL: getduration("AIPP_QUOTA_SNAPSHOT_TTL", 15*time.Minute),

		// Interruptor do desbloqueio pela leitura (RF-15).
		QuotaUnlockEnabled: getbool("AIPP_QUOTA_UNLOCK_ENABLED", true),

		// Go duration ("5s"); "0" desliga o resfriamento por recusa de
		// concorrência (RF-20) — a não-penalização continua.
		ConcurrencyCooldown: getduration("AIPP_CONCURRENCY_COOLDOWN", 5*time.Second),

		// Fila de espera por vaga (RF-21): interruptor e teto default por
		// request (Go duration, "5m"); o da chave vem do cadastro.
		KeyWaitEnabled: getbool("AIPP_KEY_WAIT_ENABLED", true),
		KeyWaitCap:     getduration("AIPP_KEY_WAIT_CAP", 5*time.Minute),

		// Manutenção de partições do usage_logs (issue #6, D9/D10).
		PartitionsMonthsAhead:   getenvInt("AIPP_PARTITIONS_MONTHS_AHEAD", 2),
		PartitionsRetentionDays: getenvInt("AIPP_PARTITIONS_RETENTION_DAYS", 90),

		DefaultOrgID: getenvInt64("DEFAULT_ORG_ID", 1),

		EnableMetrics: getbool("ENABLE_METRICS", false),
		DevMode:       getbool("DEV_MODE", true),
	}

	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Validate checa campos obrigatórios dependendo do modo.
func (c *Config) Validate() error {
	if !c.DevMode {
		var missing []string
		if c.DBDSN == "" {
			missing = append(missing, "DATABASE_URL|DB_DSN")
		}
		if c.KEKPath == "" {
			missing = append(missing, "KEK_PATH")
		}
		// Token pepper: em prod, preferimos path (arquivo readOnly via ESO).
		// Inline via env é aceitável mas desencorajado (vaza em ps/process listing).
		if c.TokenPepperPath == "" && c.TokenPepperInline == "" {
			missing = append(missing, "TOKEN_PEPPER_PATH (or AIPP_TOKEN_PEPPER)")
		}
		// Em prod, http:// para providers é PROIBIDO (mesmo se SSRF_ALLOW_HTTP=true).
		if c.SSRFAllowInsecureHTTP {
			return errors.New("config: SSRF_ALLOW_HTTP must be false in production")
		}
		if len(missing) > 0 {
			return fmt.Errorf("config: missing required env vars in prod mode: %s", strings.Join(missing, ", "))
		}
	}
	if c.LogLevel != "debug" && c.LogLevel != "info" && c.LogLevel != "warn" && c.LogLevel != "error" {
		return errors.New("config: LOG_LEVEL must be one of debug|info|warn|error")
	}
	if c.LogFormat != "json" && c.LogFormat != "text" {
		return errors.New("config: LOG_FORMAT must be json|text")
	}
	// Timeout total opcional: 0 desliga o teto absoluto; negativo não tem
	// significado e criaria um contexto já expirado.
	if c.UpstreamOverallTimeout < 0 {
		return errors.New("config: UPSTREAM_OVERALL_TIMEOUT must be >= 0")
	}
	// Escolha pela folga (RF-16): fora de 50..100 o corte não faz sentido —
	// abaixo, chave ainda utilizável seria ignorada; acima, nunca filtra.
	if c.QuotaSelectSkipPct < 50 || c.QuotaSelectSkipPct > 100 {
		return errors.New("config: AIPP_QUOTA_SELECT_SKIP_PCT must be in [50,100]")
	}
	// Thresholds de subutilização (RF-04): pct em (0,100]; dias >= 0
	// (0 = só marca na virada exata do ciclo).
	if c.UnderutilizationThresholdPct <= 0 || c.UnderutilizationThresholdPct > 100 {
		return errors.New("config: AIPP_UNDERUTILIZATION_THRESHOLD_PCT must be in (0,100]")
	}
	if c.UnderutilizationDaysBeforeReset < 0 {
		return errors.New("config: AIPP_UNDERUTILIZATION_DAYS_BEFORE_RESET must be >= 0")
	}
	// Desativação antecipada (RF-17): com a tarefa ligada, sem paralelismo a
	// rodada nunca anda. O intervalo não é validado — <= 0 simplesmente
	// desliga a tarefa, e aí a concorrência é irrelevante.
	if c.QuotaPollInterval > 0 && c.QuotaPollConcurrency < 1 {
		return errors.New("config: AIPP_QUOTA_POLL_CONCURRENCY must be >= 1")
	}
	// Leitura da cota real (RF-14): timeout 0 cortaria a leitura antes de
	// começar e TTL 0 invalidaria toda leitura — ambos precisam ser > 0.
	if c.QuotaReadTimeout <= 0 {
		return errors.New("config: AIPP_QUOTA_READ_TIMEOUT must be > 0")
	}
	if c.QuotaSnapshotTTL <= 0 {
		return errors.New("config: AIPP_QUOTA_SNAPSHOT_TTL must be > 0")
	}
	// Resfriamento por recusa de concorrência (RF-20): 0 desliga (válido);
	// negativo não tem significado — o filtro é "now < until" e um até no
	// passado já estaria expirado ao nascer.
	if c.ConcurrencyCooldown < 0 {
		return errors.New("config: AIPP_CONCURRENCY_COOLDOWN must be >= 0")
	}
	// Teto de espera por vaga (RF-21): zero cortaria a espera antes de
	// começar (a chave ocupada devolveria a recusa na hora) e negativo não
	// tem significado — vale também com a fila desligada, para uma config
	// inválida não passar a valer quando o interruptor for ligado.
	if c.KeyWaitCap <= 0 {
		return errors.New("config: AIPP_KEY_WAIT_CAP must be > 0")
	}
	// Manutenção de partições (issue #6, D9/D10): monthsAhead negativo não
	// tem significado (negativos são tratados como 0 no ensure, mas aqui já
	// normalizamos); retenção < 1 dia derrubaria partições do mês fechado
	// imediatamente — proibido.
	if c.PartitionsMonthsAhead < 0 {
		return errors.New("config: AIPP_PARTITIONS_MONTHS_AHEAD must be >= 0")
	}
	if c.PartitionsRetentionDays < 1 {
		return errors.New("config: AIPP_PARTITIONS_RETENTION_DAYS must be >= 1")
	}
	return nil
}

// LoadTokenPepper retorna o pepper efetivo (path tem precedência sobre inline).
//
// Em DEV_MODE sem nada configurado, retorna um pepper DEFAULT inseguro
// APENAS para possibilitar subir localmente sem config. Em produção o
// Validate() já rejeita config sem pepper.
//
// O pepper retornado DEVE ter pelo menos 32 bytes. O caller deve validar.
func (c *Config) LoadTokenPepper() ([]byte, error) {
	if c.TokenPepperPath != "" {
		b, err := os.ReadFile(c.TokenPepperPath)
		if err != nil {
			return nil, fmt.Errorf("config: read TOKEN_PEPPER_PATH: %w", err)
		}
		return b, nil
	}
	if c.TokenPepperInline != "" {
		return []byte(c.TokenPepperInline), nil
	}
	// Dev fallback — pepper fraco mas determinístico para dev.
	// PRODUÇÃO: o Validate() acima já impede chegar aqui.
	return []byte("DEV_MODE_INSECURE_PEPPER_DO_NOT_USE_IN_PROD_32B!"), nil
}

// === Helpers ===

func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func getenvInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// clampInt32 converte int para int32 com bounds check, evitando overflow
// silencioso quando o valor vem de env var (gosec G115). Em 64-bit, int é
// int64; int32 tem range ±2.1B. Para config de pool DB isso é mais que
// suficiente, mas clamp previne comportamento indefinido se alguém setar
// DB_MAX_CONNS=9999999999999.
func clampInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func getenvInt64(key string, def int64) int64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// getenvFloat64 lê um float64 de env var com default.
func getenvFloat64(key string, def float64) float64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func getduration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func getbool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
