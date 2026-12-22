package quota

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Gift reset — resets bancados de janela de cota (Z.ai GLM Coding Plan).
//
// O provedor concede resets que o titular aplica para zerar a janela na hora,
// antecipando a renovação natural. O consumo é manual (ação do admin no
// painel), irreversível e o gift expira: a escolha do registro fica AQUI, no
// servidor — o mais próximo de expirar entre os disponíveis — nunca na UI.
//
// A capacidade é uma EXTENSÃO opcional do leitor (GiftResetReader): quem não
// a implementa (Kimi, leitores de teste) recebe ErrGiftUnsupported; provedor
// sem gift disponível recebe ErrNoGiftAvailable. A composição espelha o
// ReadForKey: carrega chave e provedor, verifica o leitor, decifra (zeroiza
// ao fim), chama com timeout — e NÃO toca na fotografia nem na métrica de
// leitura (isto não é uma leitura de cota).
// =============================================================================

// GiftResetReader é a extensão opcional do leitor de cota para provedores com
// reset bancado. Implementada pelo Registry para a Z.ai; leitores sem a
// capacidade simplesmente não a implementam.
type GiftResetReader interface {
	// ListGiftResets devolve, por janela (5h/semanal), o gift disponível.
	// Janela sem gift fica fora do mapa; plano sem gift devolve mapa vazio.
	ListGiftResets(ctx context.Context, providerBaseURL, apiKey string) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error)
	// UseGiftReset consome o gift identificado (recordID + grantType já
	// escolhidos por quem lista — a UI nunca escolhe).
	UseGiftReset(ctx context.Context, providerBaseURL, apiKey string, kind domain.QuotaWindowKind, recordID int64, grantType string) error
}

// ErrGiftUnsupported marca provedor/leitor sem reset bancado — a UI não deve
// sequer oferecer o botão.
var ErrGiftUnsupported = errors.New("quota: provider does not support gift resets")

// ErrNoGiftAvailable marca "não há gift utilizável para esta janela agora" —
// resposta legítima do provedor, não falha de infraestrutura.
var ErrNoGiftAvailable = errors.New("quota: no gift reset available for this window")

// giftResettable diz se a janela tem reset bancado na API do provedor. Hoje,
// 5h e semanal; as demais janelas (mensal MCP) não têm gift.
func giftResettable(kind domain.QuotaWindowKind) bool {
	return kind == domain.QuotaWindow5h || kind == domain.QuotaWindowWeekly
}

// giftReader devolve a extensão de gift do leitor injetado; ok=false quando o
// leitor não implementa (ou não há leitor).
func (s *Service) giftReader() (GiftResetReader, bool) {
	ext, ok := s.reader.(GiftResetReader)
	if !ok || ext == nil {
		return nil, false
	}
	return ext, true
}

// giftComposition carrega chave e provedor, verifica a extensão de gift,
// decifra a chave (zeroiza ao fim) e roda fn com o endereço-base e o plaintext.
// Erros: carregamento envolvido com %w; leitor sem extensão →
// ErrGiftUnsupported.
func (s *Service) giftComposition(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, fn func(baseURL, plain string) error) error {
	key, err := s.keys.GetByID(ctx, orgID, keyID)
	if err != nil {
		return fmt.Errorf("quota: load key: %w", err)
	}
	prov, err := s.providers.GetByID(ctx, orgID, key.ProviderID)
	if err != nil {
		return fmt.Errorf("quota: load provider: %w", err)
	}
	if _, ok := s.giftReader(); !ok {
		return ErrGiftUnsupported
	}
	if s.dec == nil {
		return errors.New("quota: key decryptor not configured")
	}
	plain, err := s.dec.Decrypt(ctx, *key)
	if err != nil {
		s.logger.Error("gift reset: key decrypt failed", "key_id", key.ID, "err", err)
		return fmt.Errorf("quota: decrypt key: %w", err)
	}
	defer clear(plain)
	return fn(prov.BaseURL, string(plain))
}

// GiftResets devolve, por janela (5h/semanal), o gift reset disponível da
// chave. Mapa vazio = plano sem gift (não é erro).
func (s *Service) GiftResets(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error) {
	ext, _ := s.giftReader()
	var gifts map[domain.QuotaWindowKind]domain.QuotaGiftReset
	err := s.giftComposition(ctx, orgID, keyID, func(baseURL, plain string) error {
		listCtx, cancel := context.WithTimeout(ctx, s.cfg.ReadTimeout)
		defer cancel()
		var err error
		gifts, err = ext.ListGiftResets(listCtx, baseURL, plain)
		return err
	})
	if err != nil {
		return nil, err
	}
	return gifts, nil
}

// UseGiftReset consome o gift mais próximo de expirar da janela informada e
// devolve o gift consumido (para auditoria e mensagem do painel).
//
// Ordem: lista → re-verifica a expiração com o relógio local → sem gift
// utilizável → ErrNoGiftAvailable → consome o escolhido. A re-verificação é
// defesa contra o intervalo entre listagem e consumo: gift expirado não se
// consome por pressão de botão.
func (s *Service) UseGiftReset(ctx context.Context, orgID domain.OrganizationID, keyID domain.ID, kind domain.QuotaWindowKind) (domain.QuotaGiftReset, error) {
	if !giftResettable(kind) {
		return domain.QuotaGiftReset{}, fmt.Errorf("quota: window %q has no banked reset: %w", kind, ErrNoGiftAvailable)
	}
	var used domain.QuotaGiftReset
	ext, _ := s.giftReader()
	err := s.giftComposition(ctx, orgID, keyID, func(baseURL, plain string) error {
		listCtx, cancel := context.WithTimeout(ctx, s.cfg.ReadTimeout)
		gifts, listErr := ext.ListGiftResets(listCtx, baseURL, plain)
		cancel()
		if listErr != nil {
			return listErr
		}
		gift, ok := gifts[kind]
		if !ok || !gift.ExpireAt.After(s.now()) {
			return ErrNoGiftAvailable
		}
		useCtx, cancel := context.WithTimeout(ctx, s.cfg.ReadTimeout)
		defer cancel()
		if err := ext.UseGiftReset(useCtx, baseURL, plain, kind, gift.RecordID, gift.GrantType); err != nil {
			return err
		}
		used = gift
		s.logger.Info("gift reset used",
			"key_id", keyID, "window", string(kind),
			"expires_at", gift.ExpireAt.Format(time.RFC3339))
		return nil
	})
	if err != nil {
		return domain.QuotaGiftReset{}, err
	}
	return used, nil
}
