package quota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/observability"
)

// =============================================================================
// Service — orquestra a leitura de cota de uma chave.
//
// ReadForKey é a unidade: recebe a chave já carregada (com ciphertext), decide
// se o provedor tem leitor, decifra, lê com timeout, carimba a fotografia
// (KeyID/ProviderID/ReadAt), guarda na view e conta na métrica. GetKeyQuota
// envolve ReadKeyByID com o reaproveitamento pela idade máxima (SnapshotTTL).
//
// Toda tentativa conta em aipp_quota_reads_total — sucesso ou qualquer classe
// de erro. Erro nunca vira número: sem leitura, não há fotografia.
// =============================================================================

// Defaults usados quando Config vem com valores não positivos.
const (
	DefaultReadTimeout = 8 * time.Second
	DefaultSnapshotTTL = 15 * time.Minute
)

// Config ajusta a leitura de cota.
type Config struct {
	ReadTimeout time.Duration // por chamada ao provedor
	SnapshotTTL time.Duration // idade máxima de uma leitura reaproveitada
}

// Option configura o serviço (functional options).
type Option func(*Service)

// WithClock injeta o relógio (testes e reprodutibilidade).
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// readCounter é o ponto único de métrica do serviço. Produção aponta para
// observability.IncQuotaRead; testes substituem para observar a contagem.
type readCounter func(source, result string)

// Service lê a cota real das chaves e mantém a última leitura em memória.
type Service struct {
	keys      KeySource
	providers ProviderSource
	dec       domain.KeyDecryptor
	reader    domain.QuotaReader
	view      domain.QuotaView
	cfg       Config
	logger    *slog.Logger
	now       func() time.Time
	count     readCounter
}

// NewService cria o serviço. dec é o mesmo KeyDecryptor do routing engine;
// reader é o Registry de leitores por host; view pode ser nil (sem
// reaproveitamento). Config com valores não positivos recebe os defaults.
func NewService(
	keys KeySource,
	providers ProviderSource,
	dec domain.KeyDecryptor,
	reader domain.QuotaReader,
	view domain.QuotaView,
	cfg Config,
	logger *slog.Logger,
	opts ...Option,
) *Service {
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = DefaultReadTimeout
	}
	if cfg.SnapshotTTL <= 0 {
		cfg.SnapshotTTL = DefaultSnapshotTTL
	}
	if logger == nil {
		// Nunca slog.Default(): logger ausente vira descarte explícito.
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Service{
		keys:      keys,
		providers: providers,
		dec:       dec,
		reader:    reader,
		view:      view,
		cfg:       cfg,
		logger:    logger,
		now:       time.Now,
		count:     observability.IncQuotaRead,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ReadForKey lê a cota de uma chave JÁ carregada (com ciphertext).
//
// Ordem deliberada: provedor → há leitor para o host? (senão not_supported,
// SEM decifrar e SEM rede) → decifrar (zeroiza ao fim) → ReadQuota com
// timeout → carimbar KeyID/ProviderID/ReadAt → view.Put → métrica → devolver.
//
// Erros que não são *domain.QuotaError (provedor/chave não carregados, falha
// de decifragem) são de infraestrutura local e voltam envolvidos com %w.
func (s *Service) ReadForKey(ctx context.Context, orgID domain.OrganizationID, key *domain.ProviderKey) (domain.QuotaSnapshot, error) {
	if key == nil {
		return domain.QuotaSnapshot{}, errors.New("quota: nil key")
	}
	prov, err := s.providers.GetByID(ctx, orgID, key.ProviderID)
	if err != nil {
		return domain.QuotaSnapshot{}, fmt.Errorf("quota: load provider: %w", err)
	}
	host := hostOf(prov.BaseURL)

	// Sem leitor para o host: não há o que decifrar nem a quem chamar.
	if s.reader == nil || !s.reader.Supports(prov.BaseURL) {
		s.count("", string(domain.QuotaErrNotSupported))
		s.logger.Debug("quota read: no reader for provider host",
			"key_id", key.ID, "host", host)
		return domain.QuotaSnapshot{}, &domain.QuotaError{
			Kind: domain.QuotaErrNotSupported,
			Msg:  "sem leitor de cota para o host do provedor",
		}
	}

	if s.dec == nil {
		return domain.QuotaSnapshot{}, errors.New("quota: key decryptor not configured")
	}
	plain, err := s.dec.Decrypt(ctx, *key)
	if err != nil {
		s.logger.Error("quota read: key decrypt failed",
			"key_id", key.ID, "host", host, "err", err)
		return domain.QuotaSnapshot{}, fmt.Errorf("quota: decrypt key: %w", err)
	}
	defer clear(plain) // zeroiza o plaintext assim que a leitura terminar

	readCtx, cancel := context.WithTimeout(ctx, s.cfg.ReadTimeout)
	defer cancel()

	start := s.now()
	snap, rerr := s.reader.ReadQuota(readCtx, prov.BaseURL, string(plain))
	took := s.now().Sub(start)

	if rerr != nil {
		return domain.QuotaSnapshot{}, s.fail(key.ID, host, took, rerr)
	}
	if snap == nil {
		return domain.QuotaSnapshot{}, s.fail(key.ID, host, took, errNilSnapshot)
	}

	snap.KeyID = key.ID
	snap.ProviderID = prov.ID
	snap.ReadAt = s.now()
	if s.view != nil {
		s.view.Put(*snap)
	}
	s.recordOutcome(key.ID, "")
	s.count(snap.Source, resultOK)
	s.logger.Debug("quota read ok",
		"key_id", key.ID, "host", host, "source", snap.Source,
		"windows", len(snap.Windows), "duration_ms", took.Milliseconds())
	return *snap, nil
}

// ReadKeyByID carrega a chave pela org e delega a ReadForKey. Erro de
// carregamento (inclusive "não encontrada") volta envolvido com %w.
func (s *Service) ReadKeyByID(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (domain.QuotaSnapshot, error) {
	key, err := s.keys.GetByID(ctx, orgID, keyID)
	if err != nil {
		return domain.QuotaSnapshot{}, fmt.Errorf("quota: load key: %w", err)
	}
	return s.ReadForKey(ctx, orgID, key)
}

// GetKeyQuota devolve a leitura da view se mais nova que SnapshotTTL; senão
// lê de novo. force=true ignora a view.
func (s *Service) GetKeyQuota(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, force bool) (domain.QuotaSnapshot, error) {
	if !force && s.view != nil {
		if snap, ok := s.view.Get(keyID); ok && snap.IsFresh(s.now(), s.cfg.SnapshotTTL) {
			return snap, nil
		}
	}
	return s.ReadKeyByID(ctx, orgID, keyID)
}

// Reader expõe o leitor por host injetado (para consultas de Supports fora do
// fluxo de leitura, ex.: filtrar provedores com leitura suportada).
func (s *Service) Reader() domain.QuotaReader {
	return s.reader
}

// resultOK é o rótulo `result` da métrica no sucesso (os erros usam o próprio
// valor de domain.QuotaErrorKind).
const resultOK = "ok"

// recordOutcome guarda o desfecho de uma chamada ao provedor quando a view
// oferece a extensão opcional. Falhas locais anteriores à chamada não passam
// por aqui e, portanto, não apagam nem substituem o último desfecho conhecido.
func (s *Service) recordOutcome(keyID domain.ID, kind domain.QuotaErrorKind) {
	outcomes, ok := s.view.(domain.QuotaOutcomeView)
	if !ok || outcomes == nil {
		return
	}
	outcomes.PutOutcome(keyID, domain.QuotaOutcome{Kind: kind, At: s.now()})
}

// errNilSnapshot marca um leitor que devolveu (nil, nil) — violação do
// contrato; tratada como resposta não reconhecida.
var errNilSnapshot = &domain.QuotaError{
	Kind: domain.QuotaErrMalformed,
	Msg:  "leitor de cota não devolveu fotografia",
}

// fail classifica o erro do leitor, conta na métrica, loga (sem segredo) e
// devolve o erro apropriado ao caller.
func (s *Service) fail(keyID domain.ID, host string, took time.Duration, err error) error {
	kind, ok := domain.QuotaErrorKindOf(err)
	if !ok {
		// Erro fora do contrato do leitor: nunca vira número; conta como
		// resposta não reconhecida. O texto original NÃO é logado nem
		// propagado — um leitor com bug poderia embutir a chave nele.
		s.logger.Warn("quota read: reader violated contract",
			"key_id", keyID, "host", host, "error_type", fmt.Sprintf("%T", err),
			"duration_ms", took.Milliseconds())
		kind = domain.QuotaErrMalformed
		err = &domain.QuotaError{Kind: kind, Msg: "leitor de cota devolveu erro fora do contrato"}
	} else {
		var qe *domain.QuotaError
		errors.As(err, &qe)
		s.logger.Warn("quota read failed",
			"key_id", keyID, "host", host, "source", qe.Source, "kind", kind,
			"status", qe.Status, "duration_ms", took.Milliseconds())
	}
	s.recordOutcome(keyID, kind)
	s.count(quotaErrorSource(err), string(kind))
	return err
}

// quotaErrorSource devolve a origem declarada por um *domain.QuotaError.
func quotaErrorSource(err error) string {
	var qe *domain.QuotaError
	if errors.As(err, &qe) {
		return qe.Source
	}
	return ""
}

// hostOf extrai o host (sem porta, minúsculas) do endereço-base do provedor
// para logs. "unknown" se o endereço não for uma URL absoluta com host.
func hostOf(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Hostname() == "" {
		return "unknown"
	}
	return strings.ToLower(u.Hostname())
}
