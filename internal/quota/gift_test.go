package quota

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do gift reset no Service: composição chave→decifra→extensão do
// leitor, escolha do registro no servidor e sentinelas (sem capacidade, sem
// gift, janela sem reset bancado).
// =============================================================================

// giftReaderFake estende o leitor falso com a extensão opcional de gift.
type giftReaderFake struct {
	*fakeReader
	gifts     map[domain.QuotaWindowKind]domain.QuotaGiftReset
	listErr   error
	useErr    error
	listCalls int
	useCalls  int
	gotKey    string
	gotKind   domain.QuotaWindowKind
	gotRecord int64
	gotGrant  string
}

func (g *giftReaderFake) ListGiftResets(_ context.Context, _ string, apiKey string) (map[domain.QuotaWindowKind]domain.QuotaGiftReset, error) {
	g.listCalls++
	g.gotKey = apiKey
	if g.listErr != nil {
		return nil, g.listErr
	}
	return g.gifts, nil
}

func (g *giftReaderFake) UseGiftReset(_ context.Context, _ string, _ string, kind domain.QuotaWindowKind, recordID int64, grantType string) error {
	g.useCalls++
	g.gotKind, g.gotRecord, g.gotGrant = kind, recordID, grantType
	return g.useErr
}

// giftEnv monta o ambiente de teste com o leitor estendido.
func giftEnv(t *testing.T, gifts map[domain.QuotaWindowKind]domain.QuotaGiftReset) (*testEnv, *giftReaderFake) {
	t.Helper()
	e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, true)
	gr := &giftReaderFake{fakeReader: e.reader, gifts: gifts}
	e.svc.reader = gr
	return e, gr
}

func giftWeekly(expire time.Time) domain.QuotaGiftReset {
	return domain.QuotaGiftReset{RecordID: 42, ExpireAt: expire, GrantType: "GLOBAL"}
}

// TestService_GiftResets_Sucesso devolve o mapa do leitor com a chave decifrada.
func TestService_GiftResets_Sucesso(t *testing.T) {
	expire := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	e, gr := giftEnv(t, map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftWeekly(expire),
	})

	gifts, err := e.svc.GiftResets(context.Background(), testOrg, testKeyID)
	if err != nil {
		t.Fatalf("GiftResets: %v", err)
	}
	if gr.listCalls != 1 || gr.gotKey != fakeSecret {
		t.Errorf("listagem não autenticada pela chave decifrada: calls=%d key=%q", gr.listCalls, gr.gotKey)
	}
	if got, ok := gifts[domain.QuotaWindowWeekly]; !ok || got.RecordID != 42 {
		t.Errorf("gift semanal ausente ou errado: %+v (mapa %+v)", got, gifts)
	}
}

// TestService_GiftResets_SemExtensao: leitor sem a extensão → ErrGiftUnsupported.
func TestService_GiftResets_SemExtensao(t *testing.T) {
	e, _ := giftEnv(t, nil)
	e.svc.reader = e.reader // volta ao leitor básico, sem gift

	if _, err := e.svc.GiftResets(context.Background(), testOrg, testKeyID); !errors.Is(err, ErrGiftUnsupported) {
		t.Errorf("err = %v, want ErrGiftUnsupported", err)
	}
}

// TestService_UseGiftReset_Sucesso consome o gift da janela com recordId e
// grantType corretos e devolve o gift consumido.
func TestService_UseGiftReset_Sucesso(t *testing.T) {
	expire := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	e, gr := giftEnv(t, map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftWeekly(expire),
	})

	used, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowWeekly)
	if err != nil {
		t.Fatalf("UseGiftReset: %v", err)
	}
	if gr.useCalls != 1 || gr.gotKind != domain.QuotaWindowWeekly || gr.gotRecord != 42 || gr.gotGrant != "GLOBAL" {
		t.Errorf("consumo errado: calls=%d kind=%s record=%d grant=%q", gr.useCalls, gr.gotKind, gr.gotRecord, gr.gotGrant)
	}
	if used.RecordID != 42 || !used.ExpireAt.Equal(expire) {
		t.Errorf("gift consumido mal devolvido: %+v", used)
	}
}

// TestService_UseGiftReset_SemGift: janela sem gift → ErrNoGiftAvailable.
func TestService_UseGiftReset_SemGift(t *testing.T) {
	e, gr := giftEnv(t, map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindow5h: giftWeekly(time.Now().Add(time.Hour)),
	})

	if _, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowWeekly); !errors.Is(err, ErrNoGiftAvailable) {
		t.Errorf("err = %v, want ErrNoGiftAvailable", err)
	}
	if gr.useCalls != 0 {
		t.Errorf("consumo disparado sem gift disponível: %d chamadas", gr.useCalls)
	}
}

// TestService_UseGiftReset_GiftExpirado: gift listado que já expirou pelo
// relógio local não se consome (defesa contra o intervalo lista→uso).
func TestService_UseGiftReset_GiftExpirado(t *testing.T) {
	expired := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	e, gr := giftEnv(t, map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftWeekly(expired),
	})
	// Relógio do serviço DEPOIS da expiração do gift.
	e.svc.now = func() time.Time { return expired.Add(time.Minute) }

	if _, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowWeekly); !errors.Is(err, ErrNoGiftAvailable) {
		t.Errorf("err = %v, want ErrNoGiftAvailable (expirado)", err)
	}
	if gr.useCalls != 0 {
		t.Errorf("consumo de gift expirado: %d chamadas", gr.useCalls)
	}
}

// TestService_UseGiftReset_JanelaSemReset: mensal não tem reset bancado —
// erro sentinela sem tocar no leitor.
func TestService_UseGiftReset_JanelaSemReset(t *testing.T) {
	e, gr := giftEnv(t, nil)

	if _, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowMonthly); !errors.Is(err, ErrNoGiftAvailable) {
		t.Errorf("err = %v, want ErrNoGiftAvailable (mensal)", err)
	}
	if gr.listCalls != 0 || gr.useCalls != 0 {
		t.Errorf("mensal alcançou o leitor: list=%d use=%d", gr.listCalls, gr.useCalls)
	}
}

// TestService_UseGiftReset_ErroDeListagem: falha do leitor propaga.
func TestService_UseGiftReset_ErroDeListagem(t *testing.T) {
	listErr := &domain.QuotaError{Kind: domain.QuotaErrNetwork, Msg: "falha de rede"}
	e, gr := giftEnv(t, nil)
	gr.listErr = listErr

	_, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowWeekly)
	var qe *domain.QuotaError
	if !errors.As(err, &qe) || qe.Kind != domain.QuotaErrNetwork {
		t.Errorf("err = %v, want QuotaErrNetwork", err)
	}
	if gr.useCalls != 0 {
		t.Errorf("consumo após falha de listagem: %d chamadas", gr.useCalls)
	}
}

// TestService_UseGiftReset_SegredoNoLog: o log do consumo nunca contém o
// plaintext da chave.
func TestService_UseGiftReset_SegredoNoLog(t *testing.T) {
	expire := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	e, _ := giftEnv(t, map[domain.QuotaWindowKind]domain.QuotaGiftReset{
		domain.QuotaWindowWeekly: giftWeekly(expire),
	})

	if _, err := e.svc.UseGiftReset(context.Background(), testOrg, testKeyID, domain.QuotaWindowWeekly); err != nil {
		t.Fatalf("UseGiftReset: %v", err)
	}
	if strings.Contains(e.logs.String(), fakeSecret) {
		t.Errorf("log contém o plaintext da chave")
	}
}
