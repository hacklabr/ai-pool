// Package providerquota lê a cota real dos planos na API de uso de cada
// provedor (RF-14), autenticada pela própria chave do plano.
//
// O Registry implementa domain.QuotaReader por meio de uma tabela FIXA
// host → URL de uso + interpretador da resposta. A URL nunca é montada a
// partir de entrada: só o host do endereço-base do provedor decide a linha
// (sem risco de SSRF). Host fora da tabela → erro explícito not_supported —
// nunca um número inventado.
//
// Esta camada é compartilhada por todos os interpretadores: GET com
// `Authorization: Bearer`, `Accept: application/json`, timeout por contexto,
// corpo limitado e classificação das falhas de transporte. O interpretador
// (ReadFunc) recebe o status HTTP e o corpo (já limitado) e devolve a
// fotografia — sem KeyID/ProviderID/ReadAt, que quem chama carimba.
//
// Interpretadores: zai.go (Z.ai) e kimi.go (Kimi), sobre os helpers de
// decodificação de parse.go. Ambos já vêm na tabela default de NewRegistry.
//
// Extensão opcional de resets bancados (zai_gift.go): a Z.ai também expõe a
// listagem e o consumo de "gift resets" — só o host dela tem linha na tabela
// de gifts; ListGiftResets/UseGiftReset em host sem linha devolvem
// not_supported.
//
// Segurança: a chave vai só no header Authorization; o logger injetado
// recebe apenas host, status e duração — nunca a chave, a URL nem o corpo;
// e a chave é removida da mensagem de erro caso o provedor a ecoe.
// Este pacote nunca usa slog.Default().
package providerquota

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/routing"
)

// Defaults do Registry.
const (
	// DefaultTimeout é o tempo máximo de cada chamada à API de uso (por
	// contexto, somado ao timeout que o caller já tenha posto no contexto).
	DefaultTimeout = 8 * time.Second
	// DefaultMaxBody limita o corpo de uma resposta 200 (defesa DoS).
	DefaultMaxBody = 256 * 1024
	// errorBodyMax limita o corpo lido em status ≠ 200: só abastece a
	// mensagem sanitizada do erro, então 8 KiB bastam.
	errorBodyMax = 8 * 1024
)

// Tabela default: host do endereço-base do provedor → leitor. As URLs são
// constantes de wiring (nunca montadas a partir de entrada). Hosts sem
// chave no pool ficam fora do escopo; WithHost registra ou substitui linhas.
const (
	// zaiHost é o host do endereço-base da Z.ai (api.z.ai).
	zaiHost = "api.z.ai"
	// kimiHost é o host do endereço-base da Kimi (api.kimi.com).
	kimiHost = "api.kimi.com"
)

// defaultHosts devolve uma cópia da tabela default (cada Registry tem a sua).
func defaultHosts() map[string]hostEntry {
	return map[string]hostEntry{
		normalizeHost(zaiHost):  {usageURL: zaiUsageURL, read: parseZai},
		normalizeHost(kimiHost): {usageURL: kimiUsageURL, read: parseKimi},
	}
}

// ReadFunc interpreta a resposta da API de uso de um host. Recebe o status
// HTTP e o corpo (limitado) e devolve a fotografia (com Source preenchido) ou
// um *domain.QuotaError.
//
// Deve devolver erro para status ≠ 200 (use statusError). Se não devolver, o
// Registry converte a resposta em erro classificado — uma falha HTTP nunca
// vira número.
type ReadFunc func(status int, body []byte) (*domain.QuotaSnapshot, error)

// hostEntry é uma linha da tabela: URL fixa + interpretador.
type hostEntry struct {
	usageURL string
	read     ReadFunc
}

// Option configura o Registry (functional options).
type Option func(*Registry)

// WithTimeout define o tempo máximo de cada chamada ao provedor (> 0).
func WithTimeout(d time.Duration) Option {
	return func(r *Registry) {
		if d > 0 {
			r.timeout = d
		}
	}
}

// WithLogger injeta o logger (o logger sanitizado do main). Ausente ou nil,
// o Registry loga em descarte — nunca em slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(r *Registry) {
		if l != nil {
			r.logger = l
		}
	}
}

// WithMaxBody define o limite do corpo de uma resposta 200 em bytes (> 0).
func WithMaxBody(n int64) Option {
	return func(r *Registry) {
		if n > 0 {
			r.maxBody = n
		}
	}
}

// WithHost registra um host na tabela — ou substitui a linha default desse
// host: usageURL é a URL FIXA da API de uso (nunca montada a partir de
// entrada) e read interpreta a resposta. Host é o nome DNS do endereço-base
// do provedor (sem porta; minúsculas/maiúsculas indiferentes). Host ou
// interpretador vazio não é registrado.
func WithHost(host, usageURL string, read ReadFunc) Option {
	return func(r *Registry) {
		key := normalizeHost(host)
		if key == "" || usageURL == "" || read == nil {
			return
		}
		r.hosts[key] = hostEntry{usageURL: usageURL, read: read}
	}
}

// Registry implementa domain.QuotaReader sobre a tabela fixa de hosts.
//
// Imutável após NewRegistry (as opções rodam antes de qualquer leitura), então
// Supports/ReadQuota são seguros em concorrência.
type Registry struct {
	client  *http.Client
	hosts   map[string]hostEntry
	gifts   map[string]giftEntry // resets bancados por host (só a Z.ai tem linha)
	timeout time.Duration
	maxBody int64
	logger  *slog.Logger
}

// Compile-time: o adapter satisfaz a porta do domínio.
var _ domain.QuotaReader = (*Registry)(nil)

// NewRegistry cria o registro já com a tabela default (api.z.ai → zai,
// api.kimi.com → kimi). client deve ser o http.Client compartilhado do
// upstream (proxy.NewUpstreamClient, Timeout: 0 — o limite fica no contexto);
// nil usa http.DefaultClient. As opções rodam DEPOIS da tabela default:
// WithHost registra outro host ou substitui a linha default de um host
// (é assim que os testes apontam o host real para um httptest.Server).
func NewRegistry(client *http.Client, opts ...Option) *Registry {
	if client == nil {
		client = http.DefaultClient
	}
	r := &Registry{
		client:  client,
		hosts:   defaultHosts(),
		gifts:   defaultGifts(),
		timeout: DefaultTimeout,
		maxBody: DefaultMaxBody,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Supports reporta se o host do endereço-base do provedor está na tabela.
func (r *Registry) Supports(providerBaseURL string) bool {
	key := hostKey(providerBaseURL)
	if key == "" {
		return false
	}
	_, ok := r.hosts[key]
	return ok
}

// ReadQuota lê a cota na API de uso do host do endereço-base, com a chave
// (já descriptografada) no header Authorization.
//
// Classificação das falhas produzidas aqui (todas *domain.QuotaError):
//   - host fora da tabela           → not_supported (sem rede)
//   - falha de transporte/timeout   → network_error
//   - corpo 200 acima de MaxBody    → malformed_response
//   - status ≠ 200 sem erro do leitor → classificado pelo status (defesa)
//   - leitor com erro fora do contrato → malformed_response
//
// Em toda falha, Msg sai sem a chave — mesmo que o provedor a ecoe no corpo
// ou na mensagem de erro.
func (r *Registry) ReadQuota(ctx context.Context, providerBaseURL, apiKey string) (*domain.QuotaSnapshot, error) {
	host := hostKey(providerBaseURL)
	entry, ok := r.hosts[host]
	if host == "" || !ok {
		return nil, &domain.QuotaError{
			Kind: domain.QuotaErrNotSupported,
			Msg:  "sem leitor de cota para o host do provedor",
		}
	}

	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.usageURL, nil)
	if err != nil {
		// URL da tabela é constante de wiring: só falha por erro de programação.
		return nil, &domain.QuotaError{Kind: domain.QuotaErrMalformed, Msg: "URL de uso inválida"}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		// Rede, DNS, TLS ou timeout (deadline do contexto): o provedor não
		// respondeu. O erro de transporte não é propagado — pode trazer a URL.
		r.logger.Debug("quota usage request failed",
			"host", host, "duration_ms", time.Since(start).Milliseconds())
		return nil, &domain.QuotaError{Kind: domain.QuotaErrNetwork, Msg: "falha ao consultar a API de uso do provedor"}
	}
	defer func() { _ = resp.Body.Close() }()
	r.logger.Debug("quota usage response",
		"host", host, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())

	status := resp.StatusCode
	limit := r.maxBody
	if status != http.StatusOK {
		limit = errorBodyMax
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &domain.QuotaError{
			Kind: domain.QuotaErrNetwork, Status: status, Msg: "falha ao ler a resposta da API de uso",
		}
	}
	if int64(len(body)) > limit {
		if status == http.StatusOK {
			return nil, &domain.QuotaError{
				Kind: domain.QuotaErrMalformed, Status: status, Msg: "resposta da API de uso acima do limite de tamanho",
			}
		}
		body = body[:limit] // em erro, a mensagem sanitizada basta
	}
	if status != http.StatusOK {
		// Corpo de erro só abastece a mensagem: a chave sai antes de qualquer
		// truncamento, para não sobrar um pedaço dela se o provedor a ecoar.
		body = []byte(redactKey(string(body), apiKey))
	}

	snap, rerr := entry.read(status, body)
	if status != http.StatusOK && rerr == nil {
		// Defesa: uma falha HTTP nunca vira fotografia, mesmo que o
		// interpretador tenha esquecido de tratar o status.
		rerr = statusError(status, body)
	}
	if rerr != nil {
		var qe *domain.QuotaError
		if !errors.As(rerr, &qe) {
			// Erro fora do contrato: o texto original pode trazer a chave —
			// não é propagado nem logado.
			return nil, &domain.QuotaError{
				Kind: domain.QuotaErrMalformed, Status: status, Msg: "leitor de uso devolveu erro fora do contrato",
			}
		}
		if qe.Status == 0 {
			qe.Status = status
		}
		// Um envelope de falha dentro de um 200 (formato da Z.ai) pode trazer
		// a chave na msg do provedor: a mensagem devolvida nunca a contém.
		qe.Msg = redactKey(qe.Msg, apiKey)
		return nil, rerr
	}
	if snap == nil {
		return nil, &domain.QuotaError{Kind: domain.QuotaErrMalformed, Status: status, Msg: "leitor de uso não devolveu fotografia"}
	}
	return snap, nil
}

// statusError classifica uma resposta HTTP ≠ 200 da API de uso: 401/403 são
// recusa de autenticação; qualquer outro status é erro do provedor. A
// mensagem vai sanitizada e curta (routing.SanitizeUpstreamMessage) — nunca
// contém a chave. O interpretador preenche Source.
func statusError(status int, body []byte) *domain.QuotaError {
	kind := domain.QuotaErrProvider
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		kind = domain.QuotaErrAuthFailed
	}
	return &domain.QuotaError{Kind: kind, Status: status, Msg: routing.SanitizeUpstreamMessage(body)}
}

// redactKey troca a chave por [redacted] no texto — defesa em profundidade
// para o caso de o provedor ecoá-la no corpo ou na mensagem de erro: a
// mensagem de erro nunca contém a chave (domain.QuotaError.Msg).
func redactKey(text, apiKey string) string {
	if text == "" || apiKey == "" {
		return text
	}
	return strings.ReplaceAll(text, apiKey, "[redacted]")
}

// hostKey extrai a chave de tabela (host sem porta, minúsculas) do endereço-
// base do provedor. Vazio se não for uma URL absoluta com host.
func hostKey(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return ""
	}
	return normalizeHost(u.Hostname())
}

// normalizeHost canonicaliza um host para a chave da tabela: sem porta,
// minúsculas, sem espaços.
func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host
}
