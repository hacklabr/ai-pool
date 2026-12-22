// Package admin implementa a UI e API administrativa do AI Provider Pool.
//
// Separação de camadas (spec §3.6.5):
//
//	/v1/*          → Proxy Core (Bearer sk-aipp-...)              [pacote proxy]
//	/web/*         → UI pública (login, logout) — sem auth prévia
//	/web/{dashboard,admin/*,me/*} → UI autenticada (Session)       [este pacote]
//	/api/web/*     → API admin autenticada (Session + CSRF)       [este pacote]
//	    /me/*      → próprio usuário (qualquer role)
//	    /admin/*   → gestão (role=admin)
//
// Auth: SESSÃO server-side cookie httpOnly + CSRF double-submit. SEGREGADA do
// Bearer do proxy. AuthFilter ramifica por rota.
//
// Mux PRÓPRIO via net/http.ServeMux (não usa web.Router do Beego). Templates
// são renderizados via html/template (Go stdlib) com HTMX para interatividade.
// Assets estáticos (CSS próprio) servidos via embed.FS; JS libs (HTMX, Alpine,
// ECharts) via CDN por pragmatismo (documentado em web/README.md).
package admin

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// keyStore é a porta de persistência de chaves consumida pelos handlers admin
// (cadastro, edição, teste e transições de estado). Satisfeita por
// *postgres.KeyRepo; os handlers dependem só desta interface, o que permite
// testá-los com fakes, sem banco.
type keyStore interface {
	keyReactivator
	keyTestStatusWriter
	Create(ctx context.Context, k *domain.ProviderKey) (domain.ID, error)
	GetByID(ctx context.Context, orgID domain.OrganizationID, id domain.ID) (*domain.ProviderKey, error)
	ListAll(ctx context.Context, orgID domain.OrganizationID) ([]domain.ProviderKey, error)
	UpdateMetadata(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, label string, uaOverride, planName *string, planRenewalDate *time.Time, planQuotaTokens *int64, concurrencyWaitCap *time.Duration) error
	Delete(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) error
	TransitionToManualDisabled(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) error
}

// auditStore é a porta de auditoria consumida pelos handlers admin: append
// best-effort dos eventos e listagem paginada da tela de auditoria.
// Satisfeita por *postgres.AuditRepo.
type auditStore interface {
	Append(ctx context.Context, e postgres.AuditEntry) error
	List(ctx context.Context, orgID int64, filter postgres.AuditFilter, limit, offset int) ([]postgres.AuditLogEntry, int, error)
}

// keyPoolNotifier é a porta mínima para tirar uma chave das candidatas do LRU
// quando ela sai do pool por decisão do admin (RF-22). Satisfeita pelo LRU em
// memória do routing engine — toda domain.LRUStore serve; o main injeta a
// MESMA instância do engine via SetKeyPoolNotifier.
type keyPoolNotifier interface {
	OnKeyDisabled(ctx context.Context, keyID domain.ID) error
}

// Compile-time: os adapters concretos satisfazem as ports do App.
var (
	_ keyStore        = (*postgres.KeyRepo)(nil)
	_ auditStore      = (*postgres.AuditRepo)(nil)
	_ keyPoolNotifier = (domain.LRUStore)(nil)
)

// App carrega todas as dependências da admin/UI via struct (DI explícita).
//
// Mantida como struct (não globais) para facilitar testes com mocks e permitir
// múltiplas instâncias (ex.: testes paralelos).
type App struct {
	pool         *pgxpool.Pool
	sessions     domain.SessionStore
	userRepo     *postgres.UserRepo
	tokenRepo    *postgres.TokenRepo
	providerRepo *postgres.ProviderRepo
	keyRepo      keyStore
	// usageRepo e auditRepo expõem leituras para o Dashboard e a tela de
	// Auditoria. São nil-safe: se não inicializados (ex.: testes sem DB),
	// os handlers retornam 503 graceful em vez de nil-panic.
	usageRepo *postgres.UsageLogRepo
	auditRepo auditStore
	// renderer renderiza templates HTML. Inicializado em SetTemplates().
	// Se nil (ex.: testes), handlers HTML respondem 503.
	renderer *templateRenderer
	// staticFS serve assets estáticos (CSS). Inicializado em SetStaticFS().
	staticFS  fs.FS
	pepper    []byte
	fakeHash  string // hash fake para timing equalization no login
	cookieCfg cookieConfig
	devMode   bool   // influencia Secure flag do cookie (dev permite http)
	publicURL string // URL externa do serviço (convites / config clientes)
	// rateLimiter (F6) — usado para rate-limit do /web/login por IP (anti brute-force).
	rateLimiter domain.RateLimiter
	// encryptor (F7) — cifra valores de chaves de provedores ao criar.
	// Em DEV_MODE pode ser nil (usa plaintext direto); em prod é AESGCMCrypto.
	encryptor domain.KeyEncryptor
	// decryptor — decifra valores de chaves para o "teste de chave" (POST /keys/{id}/test).
	// Reaproveita o mesmo KeyDecryptor do routing engine (AESGCMCrypto em prod,
	// IdentityDecryptor em DEV). nil-safe: handlers de teste respondem 503 se nil.
	decryptor domain.KeyDecryptor
	// upstreamClient — http.Client para chamadas aos provedores no teste de chave.
	// Compartilhado com o proxy.NewUpstreamClient (connection pooling). nil-safe.
	upstreamClient *http.Client
	// invitationRepo e modelRepo são usados para convites de usuários.
	invitationRepo *postgres.InvitationRepo
	modelRepo      *postgres.ModelRepo
	// modelSyncRunner executa rodadas de sincronização do catálogo de modelos
	// sob demanda (issue #25, botão "Sincronizar agora"). Satisfeita pelo
	// *modelsync.Syncer do wiring do main (mesma instância do job periódico).
	// nil-safe: sem runner, POST /api/web/admin/models/sync responde 503.
	modelSyncRunner ModelSyncRunner
	// quotaMeasurementRepo lê as medições empíricas de cota (issue #20,
	// RF-05) para o denominador calibrado na página de chaves.
	quotaMeasurementRepo *postgres.KeyQuotaMeasurementRepo
	// keyQuotaService lê a cota REAL da chave na API de uso do provedor
	// (RF-14) para o trecho "cota no provedor" do cartão de chaves.
	// nil-safe: sem o serviço, o trecho diz que a leitura não está configurada.
	keyQuotaService KeyQuotaService
	// quotaOutcomeView lê o desfecho da última tentativa por chave. É opcional:
	// sem ele, o cartão mantém exatamente a apresentação de status/retorno antiga.
	quotaOutcomeView domain.QuotaOutcomeView
	// keyReturnRepo permite testar o fragmento OOB sem DB; em produção, quando
	// nil, o carregamento usa o mesmo keyRepo concreto das demais operações.
	keyReturnRepo keyReturnSource
	// quotaUnlock corrige, em segundo plano, a data de desbloqueio de uma
	// chave desativada pelo teste (429) pela leitura da cota real (RF-15).
	// nil-safe: sem o corretor, a data provisória fica valendo.
	quotaUnlock QuotaUnlockScheduler
	// giftResetService lê e consome os resets bancados de janela (gift reset
	// da Z.ai) para o botão "antecipar renovação" do trecho de cota.
	// nil-safe: sem o serviço, o botão não aparece e o POST responde aviso.
	giftResetService KeyGiftResetService
	// Thresholds de subutilização (issue #20, RF-04) — defaults 30%/2 dias;
	// injetados via SetUnderutilizationThresholds a partir da config.
	underutilizationThresholdPct float64
	underutilizationDays         int
	// keyPoolNotifier tira uma chave das candidatas do LRU quando o admin a
	// desativa manualmente (RF-22, #68). nil-safe: sem notificador injetado,
	// a transição segue sem notificar, como antes — a chave sai do pool só
	// na próxima reconstrução. Injetado via SetKeyPoolNotifier.
	keyPoolNotifier keyPoolNotifier
	// keyOccupancyView lê a ocupação de cada chave (em curso, ocupada, na
	// fila) para o selo "ocupada" e o rodapé do cartão (RF-21, #67). Deve
	// ser a MESMA instância do KeySlots do routing. nil-safe: sem a view, os
	// campos ficam ausentes da lista e o cartão não mostra ocupação — nunca
	// 500. Injetada via SetKeyOccupancyView.
	keyOccupancyView domain.KeyOccupancyView
	// logger registra avisos best-effort dos handlers (ex.: falha ao
	// notificar o LRU). nil-safe: sem logger, nada é registrado — nunca cai
	// para slog.Default(), que não passa pelo SanitizingHandler do main.
	logger *slog.Logger
}

// cookieConfig parametriza flags dos cookies de sessão/CSRF.
type cookieConfig struct {
	SessionName string // "aipp_sess"
	CSRFName    string // "aipp_csrf"
	Domain      string // vazio = host corrente
	Path        string // "/"
	// Secure=false em DEV_MODE (permite http://localhost); true em prod.
	Secure bool
	// SameSite=Lax permite que o cookie acompanhe navegação top-level (login),
	// mas bloqueia CSRF cross-site em forms (combinado com double-submit CSRF).
	SameSite http.SameSite
	// MaxAge da sessão em segundos (alinhado ao TTL do SessionStore).
	MaxAge int
}

// NewApp cria o App admin com todas as dependências.
//
// fakeHash deve vir de domain.NewFakePasswordHash() — usado em timing
// equalization no login (usuário inexistente → compara contra fake hash).
func NewApp(
	pool *pgxpool.Pool,
	sessions domain.SessionStore,
	pepper []byte,
	devMode bool,
	publicURL string,
) *App {
	a := &App{
		pool:         pool,
		sessions:     sessions,
		userRepo:     postgres.NewUserRepo(pool),
		tokenRepo:    postgres.NewTokenRepo(pool),
		providerRepo: postgres.NewProviderRepo(pool),
		keyRepo:      postgres.NewKeyRepo(pool),
		// usageRepo e auditRepo inicializados aqui (leitura para Dashboard/Audit).
		usageRepo: postgres.NewUsageLogRepo(pool),
		auditRepo: postgres.NewAuditRepo(pool),
		pepper:    pepper,
		fakeHash:  domain.NewFakePasswordHash(),
		cookieCfg: cookieConfig{
			SessionName: "aipp_sess",
			CSRFName:    "aipp_csrf",
			Path:        "/",
			Secure:      !devMode, // dev permite http; prod exige https
			SameSite:    http.SameSiteLaxMode,
			MaxAge:      int(domain.SessionTTLDefault.Seconds()),
		},
		devMode:        devMode,
		publicURL:      strings.TrimRight(publicURL, "/"),
		invitationRepo: postgres.NewInvitationRepo(pool),
		modelRepo:      postgres.NewModelRepo(pool),
		// Defaults de subutilização (RF-04); override via setter com a config.
		quotaMeasurementRepo:         postgres.NewKeyQuotaMeasurementRepo(pool),
		underutilizationThresholdPct: 30,
		underutilizationDays:         2,
	}
	return a
}

// SetUnderutilizationThresholds injeta os thresholds de subutilização
// (issue #20, RF-04) a partir da config (AIPP_UNDERUTILIZATION_*).
func (a *App) SetUnderutilizationThresholds(pct float64, days int) {
	if pct > 0 && pct <= 100 {
		a.underutilizationThresholdPct = pct
	}
	if days >= 0 {
		a.underutilizationDays = days
	}
}

// SetRateLimiter injeta o rate limiter (F6) para proteção brute-force do login.
func (a *App) SetRateLimiter(rl domain.RateLimiter) {
	a.rateLimiter = rl
}

// SetEncryptor injeta o cifrador (F7) para envelope encryption de chaves.
func (a *App) SetEncryptor(enc domain.KeyEncryptor) {
	a.encryptor = enc
}

// SetDecryptor injeta o decifrador usado no teste de chaves (POST /keys/{id}/test
// e /keys/test-all). Em DEV_MODE pode ser nil — handlers de teste respondem 503.
// Reaproveita o mesmo decryptor do routing engine (AESGCMCrypto em prod).
func (a *App) SetDecryptor(dec domain.KeyDecryptor) {
	a.decryptor = dec
}

// SetUpstreamClient injeta o http.Client para chamadas aos provedores no teste
// de chaves. Tipicamente o mesmo *http.Client do proxy.NewUpstreamClient.
func (a *App) SetUpstreamClient(c *http.Client) {
	a.upstreamClient = c
}

// SetModelSyncRunner injeta o sincronizador do catálogo de modelos (issue #25,
// botão "Sincronizar agora"). Deve ser a MESMA instância usada pelo job
// periódico/CLI no main. Nil-safe: sem runner, a rota de sync responde 503.
func (a *App) SetModelSyncRunner(r ModelSyncRunner) {
	a.modelSyncRunner = r
}

// SetKeyQuotaService injeta o leitor da cota real (RF-14) usado pelo trecho
// "cota no provedor" dos cartões de chaves. Deve ser a MESMA instância da
// leitura periódica (mesma view em memória). Nil-safe: sem o serviço, o
// trecho exibe "leitura de cota não configurada".
func (a *App) SetKeyQuotaService(s KeyQuotaService) {
	a.keyQuotaService = s
}

// SetQuotaOutcomeView injeta a visão do desfecho da última leitura por chave.
// Deve ser a MESMA instância da view usada pelo serviço de cota. Nil-safe: sem
// ela, a página e o fragmento não alteram a apresentação de retorno da chave.
func (a *App) SetQuotaOutcomeView(v domain.QuotaOutcomeView) {
	a.quotaOutcomeView = v
}

// SetKeyPoolNotifier injeta o notificador que tira uma chave das candidatas
// do LRU no disable manual (RF-22, #68). Deve ser a MESMA store em memória do
// routing engine (domain.LRUStore). Nil-safe: sem notificador, o handler
// desativa a chave sem notificar — nada quebra.
func (a *App) SetKeyPoolNotifier(n keyPoolNotifier) {
	a.keyPoolNotifier = n
}

// SetKeyOccupancyView injeta a vista de ocupação das chaves (RF-21, #67):
// em-voo, ocupação e fila, lidos do MESMO KeySlots do routing engine. Nil-
// safe: sem a view, a lista de chaves omite inflight/saturated/waiters e o
// painel não mostra o selo "ocupada" — nada quebra.
func (a *App) SetKeyOccupancyView(v domain.KeyOccupancyView) {
	a.keyOccupancyView = v
}

// SetLogger injeta o logger do main para os avisos best-effort dos handlers
// (ex.: falha ao notificar o LRU). Nil-safe: sem logger, nada é registrado —
// o pacote nunca recorre ao slog.Default() (fora do SanitizingHandler).
func (a *App) SetLogger(l *slog.Logger) {
	a.logger = l
}

// SetTemplates injeta o renderizador de templates HTML (F8). Sem isto, os
// handlers HTML respondem 503 (permite que o App funcione sem templates em
// ambientes de teste ou se o embed.FS falhar ao carregar).
func (a *App) SetTemplates(r *templateRenderer) {
	a.renderer = r
}

// SetStaticFS injeta o fs.FS que serve assets estáticos (CSS). Tipicamente
// aponta para o subtree "static" do embed.FS do pacote web.
func (a *App) SetStaticFS(s fs.FS) {
	a.staticFS = s
}

// Handler retorna o http.Handler para as rotas admin (prefixo /web e /api/web).
//
// O main.go monta este handler no mux composto para os paths correspondentes
// (tudo que NÃO é /healthz, /readyz, /v1/* cai aqui se casar com /web ou
// /api/web; o placeholder HTML "/" também é tratado aqui).
//
// Estrutura de rotas (F8):
//
//	Públicas (sem auth):
//	  GET  /web/login            → página de login (HTML)
//	  POST /web/login            → autentica, cria sessão
//	  POST /web/logout           → encerra sessão
//	  GET  /invite/{token}       → script bash de setup por convite
//	  GET  /setup/update-models.sh      → script de atualização do catálogo (RF-13)
//	  GET  /setup/configure-opencode.sh → script de configuração com conta existente (RF-23)
//	  GET  /                     → redirect para dashboard/login conforme sessão
//
//	Estáticos (sem auth):
//	  GET  /static/*             → CSS próprio (embed.FS)
//
//	UI autenticada (Session, role-agnostic):
//	  GET  /web/dashboard        → dashboard admin (role=admin) ou "meu uso"
//	  GET  /web/me/tokens        → meus tokens (HTML)
//	  GET  /web/me/usage         → meu uso (HTML)
//	  GET  /web/me               → perfil próprio (alias /api/web/me)
//
//	UI admin (Session + role=admin):
//	  GET  /web/admin/users      → gestão de usuários (HTML)
//	  GET  /web/admin/providers  → gestão de provedores (HTML)
//	  GET  /web/admin/keys       → gestão de chaves (HTML)
//	    GET  /web/admin/keys/{id}/quota → trecho "cota no provedor" (fragmento HTMX, RF-14)
//	  GET  /web/admin/audit      → auditoria (HTML)
//
//	API JSON autenticada (Session + CSRF em mutações):
//	  /api/web/me/*              → próprio usuário (tokens, dados)
//	  /api/web/admin/users       → CRUD usuários
//	  /api/web/admin/providers   → CRUD provedores
//	  /api/web/admin/keys        → CRUD chaves + force-enable/disable
//	  /api/web/admin/dashboard   → JSON para gráficos ECharts (NOVO F8)
//	  /api/web/admin/audit       → JSON paginado para auditoria (NOVO F8)
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()

	// === Estáticos: CSS próprio (embed.FS) ===
	// JS libs (HTMX/Alpine/ECharts) via CDN — ver web/README.md.
	if a.staticFS != nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(a.staticFS))))
	}

	// === Rotas públicas (sem auth prévia) ===
	mux.HandleFunc("POST /web/login", a.handleLogin)
	mux.HandleFunc("POST /web/logout", a.handleLogout)
	mux.HandleFunc("GET /web/login", a.handleLoginPage)
	// Convites: script de setup (GET) e aceite (POST) são públicos.
	mux.HandleFunc("GET /invite/{token}", a.handleInviteScript)
	mux.HandleFunc("POST /api/web/invite/{token}/accept", a.handleInviteAccept)
	// RF-13: script público de atualização do catálogo no cliente OpenCode
	// (não carrega segredo — o token sai do arquivo local do usuário).
	mux.HandleFunc("GET /setup/update-models.sh", a.handleUpdateModelsScript)
	// RF-23: script público de configuração do OpenCode a partir de conta
	// existente (login; não carrega segredo — credenciais digitadas no
	// terminal e o token nasce na sessão).
	mux.HandleFunc("GET /setup/configure-opencode.sh", a.handleConfigureOpencodeScript)
	// Usamos /{$} (match EXATO em "/", sem subtree) para evitar conflito com
	// os mounts "/web/me/", "/web/dashboard", "/web/admin/", "/api/web/me/",
	// "/api/web/admin/" — o Go 1.22+ ServeMux panic se "GET /" (subtree)
	// coexiste com patterns sem método mais específicos em path. {$} força
	// match somente em "GET /" literal; outras rotas caem em seus handlers
	// específicos, e paths não-casados retornam 404 (comportamento desejado).
	mux.HandleFunc("GET /{$}", a.handleIndex) // redirect baseado em sessão

	// === Páginas HTML autenticadas (/web/me/*) — qualquer role ===
	// Envoltas em sessionAuthMiddleware (sem exigir CSRF em GET — padrão do
	// csrfMiddleware). Mutations via HTMX exigirão CSRF no header X-CSRF-Token.
	mePages := http.NewServeMux()
	mePages.HandleFunc("GET /web/me/tokens", a.handlePageMyTokens)
	mePages.HandleFunc("GET /web/me/usage", a.handlePageMyUsage)
	mePages.HandleFunc("GET /web/me", a.handlePageMyTokens) // alias
	mux.Handle("/web/me/", a.sessionAuthMiddleware(mePages))

	// === Páginas HTML autenticadas (role-agnostic) — dashboard ===
	// Dashboard é mostrado para qualquer role autenticada; admin vê KPIs globais,
	// user comum vê apenas "meu uso" (o handler decide conforme role).
	dashPages := http.NewServeMux()
	dashPages.HandleFunc("GET /web/dashboard", a.handlePageDashboard)
	mux.Handle("/web/dashboard", a.sessionAuthMiddleware(dashPages))

	// === Páginas HTML admin (/web/admin/*) — role=admin ===
	adminPages := http.NewServeMux()
	adminPages.HandleFunc("GET /web/admin/users", a.handlePageAdminUsers)
	adminPages.HandleFunc("GET /web/admin/users/{id}", a.handlePageAdminUserDetail)
	adminPages.HandleFunc("GET /web/admin/providers", a.handlePageAdminProviders)
	adminPages.HandleFunc("GET /web/admin/models", a.handlePageAdminModels)
	adminPages.HandleFunc("GET /web/admin/keys", a.handlePageAdminKeys)
	// Cota real por chave (RF-14): fragmento HTML carregado sob demanda por
	// cartão (HTMX). GET no grupo de páginas — sessão + papel admin, sem CSRF.
	adminPages.HandleFunc("GET /web/admin/keys/{id}/quota", a.handleAdminKeyQuota)
	adminPages.HandleFunc("GET /web/admin/tokens", a.handlePageAdminTokens)
	adminPages.HandleFunc("GET /web/admin/audit", a.handlePageAdminAudit)
	adminPages.HandleFunc("GET /web/admin/usage", a.handlePageAdminUsageStats)
	mux.Handle("/web/admin/", a.sessionAuthMiddleware(a.requireRoleMiddleware(domain.RoleAdmin, adminPages)))

	// === /api/web/me/* — próprio usuário (qualquer role) ===
	// AuthFilter (Session+CSRF) aplicado via grupo.
	me := http.NewServeMux()
	me.HandleFunc("GET /api/web/me", a.handleGetMe)
	me.HandleFunc("GET /api/web/me/usage", a.handleMyUsageData)
	me.HandleFunc("GET /api/web/me/tokens", a.handleListMyTokens)
	me.HandleFunc("POST /api/web/me/tokens", a.handleCreateMyToken)
	me.HandleFunc("DELETE /api/web/me/tokens/{id}", a.handleRevokeMyToken)
	mux.Handle("/api/web/me/", a.withSessionAuth(me))

	// === /api/web/admin/* — gestão (role=admin) ===
	adminGrp := http.NewServeMux()
	adminGrp.HandleFunc("GET /api/web/admin/users", a.handleAdminListUsers)
	adminGrp.HandleFunc("POST /api/web/admin/users", a.handleAdminCreateUser)
	adminGrp.HandleFunc("GET /api/web/admin/users/{id}", a.handleAdminGetUser)
	adminGrp.HandleFunc("PATCH /api/web/admin/users/{id}", a.handleAdminUpdateUser)
	adminGrp.HandleFunc("DELETE /api/web/admin/users/{id}", a.handleAdminDeleteUser)
	adminGrp.HandleFunc("PATCH /api/web/admin/users/{id}/status", a.handleAdminSetUserStatus)
	adminGrp.HandleFunc("POST /api/web/admin/users/{id}/password", a.handleAdminSetUserPassword)
	adminGrp.HandleFunc("GET /api/web/admin/providers", a.handleAdminListProviders)
	adminGrp.HandleFunc("POST /api/web/admin/providers", a.handleAdminCreateProvider)
	adminGrp.HandleFunc("GET /api/web/admin/providers/{id}", a.handleAdminGetProvider)
	adminGrp.HandleFunc("PATCH /api/web/admin/providers/{id}", a.handleAdminUpdateProvider)
	adminGrp.HandleFunc("DELETE /api/web/admin/providers/{id}", a.handleAdminDeleteProvider)
	adminGrp.HandleFunc("POST /api/web/admin/providers/{id}/toggle-active", a.handleAdminToggleProviderActive)
	adminGrp.HandleFunc("GET /api/web/admin/models", a.handleAdminListModels)
	adminGrp.HandleFunc("POST /api/web/admin/models", a.handleAdminCreateModel)
	// Sync do catálogo sob demanda (issue #25, botão "Sincronizar agora").
	// Registrado ANTES das rotas {id} por clareza (o ServeMux do Go 1.22+
	// prefere o segmento literal "sync" sobre o wildcard {id}).
	adminGrp.HandleFunc("POST /api/web/admin/models/sync", a.handleAdminSyncModels)
	adminGrp.HandleFunc("GET /api/web/admin/models/{id}", a.handleAdminGetModel)
	adminGrp.HandleFunc("PATCH /api/web/admin/models/{id}", a.handleAdminUpdateModel)
	adminGrp.HandleFunc("DELETE /api/web/admin/models/{id}", a.handleAdminDeleteModel)
	adminGrp.HandleFunc("POST /api/web/admin/models/{id}/toggle-active", a.handleAdminToggleModelActive)
	adminGrp.HandleFunc("GET /api/web/admin/keys", a.handleAdminListKeys)
	adminGrp.HandleFunc("POST /api/web/admin/keys", a.handleAdminCreateKey)
	adminGrp.HandleFunc("GET /api/web/admin/keys/{id}", a.handleAdminGetKey)
	adminGrp.HandleFunc("PATCH /api/web/admin/keys/{id}", a.handleAdminUpdateKey)
	adminGrp.HandleFunc("DELETE /api/web/admin/keys/{id}", a.handleAdminDeleteKey)
	adminGrp.HandleFunc("POST /api/web/admin/keys/{id}/force-disable", a.handleAdminForceDisableKey)
	adminGrp.HandleFunc("POST /api/web/admin/keys/{id}/force-enable", a.handleAdminForceEnableKey)
	// Gift reset (reset bancado da Z.ai): consome o gift da janela informada
	// e devolve o fragmento de cota atualizado (HTML pro HTMX; o desfecho —
	// sucesso ou falha — vai renderizado dentro do fragmento).
	adminGrp.HandleFunc("POST /api/web/admin/keys/{id}/quota/gift-reset", a.handleAdminKeyQuotaGiftReset)
	// Teste de chaves: chama o provedor com /chat/completions (max_tokens=1)
	// e atualiza o status da chave conforme a resposta (enabled/auto_disabled).
	adminGrp.HandleFunc("POST /api/web/admin/keys/{id}/test", a.handleAdminTestKey)
	adminGrp.HandleFunc("POST /api/web/admin/keys/test-all", a.handleAdminTestAllKeys)
	adminGrp.HandleFunc("GET /api/web/admin/tokens", a.handleAdminListTokens)
	adminGrp.HandleFunc("POST /api/web/admin/tokens/{id}/revoke", a.handleAdminRevokeToken)
	adminGrp.HandleFunc("DELETE /api/web/admin/tokens/{id}", a.handleAdminDeleteToken)
	// Convites de usuários.
	adminGrp.HandleFunc("GET /api/web/admin/invitations", a.handleAdminListInvitations)
	adminGrp.HandleFunc("POST /api/web/admin/invitations", a.handleAdminCreateInvitation)
	adminGrp.HandleFunc("PATCH /api/web/admin/invitations/{id}/revoke", a.handleAdminRevokeInvitation)
	adminGrp.HandleFunc("DELETE /api/web/admin/invitations/{id}", a.handleAdminDeleteInvitation)
	// NOVO F8: endpoints JSON para Dashboard (ECharts) e Auditoria.
	adminGrp.HandleFunc("GET /api/web/admin/dashboard", a.handleAdminDashboardData)
	adminGrp.HandleFunc("GET /api/web/admin/usage/stats", a.handleAdminUsageStatsData)
	adminGrp.HandleFunc("GET /api/web/admin/audit", a.handleAdminAuditData)
	mux.Handle("/api/web/admin/", a.withAdminAuth(adminGrp))

	return mux
}

// withSessionAuth envolve o handler com SessionAuth + CSRF (para mutações).
// Usado para /api/web/me/* (qualquer role).
//
// Ordem de execução (request): csrf → sessionAuth → handler.
//   - csrf valida cookie+header em mutações (double-submit).
//   - sessionAuth popula ctx com a sessão do cookie.
func (a *App) withSessionAuth(h http.Handler) http.Handler {
	return a.csrfMiddleware(a.sessionAuthMiddleware(h))
}

// withAdminAuth envolve com SessionAuth + CSRF + RequireRole(admin).
// Usado para /api/web/admin/*.
//
// Ordem de execução (request): csrf → sessionAuth → requireRole → handler.
//   - csrf valida CSRF (double-submit, não depende de sessão).
//   - sessionAuth popula ctx com a sessão (deve vir ANTES de requireRole).
//   - requireRole checa role do ctx populado (default-deny se não for admin).
//
// Bug fix F9: ordem anterior csrf(requireRole(sessionAuth(h))) fazia
// requireRole executar ANTES de sessionAuth popular o ctx, retornando
// sempre 500 "auth middleware misconfigured" para /api/web/admin/*. A ordem
// abaixo inverte sessionAuth/requireRole para que o ctx seja populado a tempo.
func (a *App) withAdminAuth(h http.Handler) http.Handler {
	return a.csrfMiddleware(a.sessionAuthMiddleware(a.requireRoleMiddleware(domain.RoleAdmin, h)))
}
