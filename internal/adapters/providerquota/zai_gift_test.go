package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/quota"
)

// =============================================================================
// Testes do gift reset da Z.ai (zai_gift.go): interpretador da listagem,
// escolha do registro e consumo via Registry com httptest.Server.
// =============================================================================

// Compile-time: o Registry satisfaz a extensão opcional de gift do serviço de
// cota — é o que o main injeta no admin pela porta KeyGiftResetService.
var _ quota.GiftResetReader = (*Registry)(nil)

// giftNow é o relógio de referência dos testes de interpretação (fixo).
var giftNow = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

// zaiGiftBody monta um corpo da listagem com uma lista de gifts.
func zaiGiftBody(field string, records ...map[string]any) []byte {
	body, _ := json.Marshal(map[string]any{
		"code":    200,
		"success": true,
		"data":    map[string]any{field: records},
	})
	return body
}

func giftRecord(id int64, expire string, available bool) map[string]any {
	return map[string]any{"recordId": id, "expireTime": expire, "available": available, "grantType": "GLOBAL"}
}

// wantQuotaErr afirma que err é *domain.QuotaError com a kind esperada.
func wantQuotaErr(t *testing.T, err error, kind domain.QuotaErrorKind) {
	t.Helper()
	var qe *domain.QuotaError
	if !errors.As(err, &qe) {
		t.Fatalf("err = %v (%T), want *domain.QuotaError", err, err)
	}
	if qe.Kind != kind {
		t.Fatalf("kind = %s, want %s", qe.Kind, kind)
	}
}

// TestParseZaiGiftList_EscolheOMaisProximoDeExpirar: entre os disponíveis da
// mesma lista vale a expiração mais próxima (gasta primeiro o que expira
// primeiro); indisponível, expirado e malformado são pulados.
func TestParseZaiGiftList_EscolheOMaisProximoDeExpirar(t *testing.T) {
	body := zaiGiftBody("weekResets",
		giftRecord(1, "2026-12-25 00:00:00", true),                                     // disponível, mais longe
		giftRecord(2, "2026-12-23 00:00:00", true),                                     // disponível, mais perto ← escolhido
		giftRecord(3, "2026-12-24 00:00:00", false),                                    // indisponível
		giftRecord(4, "2026-12-21 00:00:00", true),                                     // já expirado (antes de giftNow)
		map[string]any{"recordId": "x", "expireTime": "não é data", "available": true}, // malformado
	)
	gifts, err := parseZaiGiftList(http.StatusOK, body, giftNow)
	if err != nil {
		t.Fatalf("parseZaiGiftList: %v", err)
	}
	got, ok := gifts[domain.QuotaWindowWeekly]
	if !ok || got.RecordID != 2 {
		t.Errorf("gift escolhido = %+v (ok=%v), want recordId 2", got, ok)
	}
	// +08:00: "2026-12-23 00:00:00" em Pequim é 22/12 16:00 UTC.
	wantUTC := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
	if !got.ExpireAt.Equal(wantUTC) {
		t.Errorf("ExpireAt = %v, want %v (fuso +08:00)", got.ExpireAt.UTC(), wantUTC)
	}
	if _, has5h := gifts[domain.QuotaWindow5h]; has5h {
		t.Errorf("lista 5h ausente no corpo não deve produzir gift")
	}
}

// TestParseZaiGiftList_ListasAusentes: plano sem gift → mapa vazio, sem erro.
func TestParseZaiGiftList_ListasAusentes(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"code": 200, "success": true, "data": map[string]any{}})
	gifts, err := parseZaiGiftList(http.StatusOK, body, giftNow)
	if err != nil {
		t.Fatalf("parseZaiGiftList: %v", err)
	}
	if len(gifts) != 0 {
		t.Errorf("gifts = %+v, want vazio", gifts)
	}
}

// TestParseZaiGiftList_EnvelopeDeFalha: recusa de credencial dentro de um 200.
func TestParseZaiGiftList_EnvelopeDeFalha(t *testing.T) {
	body := []byte(`{"code":1001,"success":false,"msg":"invalid token"}`)
	_, err := parseZaiGiftList(http.StatusOK, body, giftNow)
	wantQuotaErr(t, err, domain.QuotaErrAuthFailed)
}

// TestParseZaiGiftList_Status401: status HTTP de recusa vira auth_failed.
func TestParseZaiGiftList_Status401(t *testing.T) {
	_, err := parseZaiGiftList(http.StatusUnauthorized, nil, giftNow)
	wantQuotaErr(t, err, domain.QuotaErrAuthFailed)
}

// TestRegistry_GiftListEUse_HappyPath exercita os dois endpoints contra um
// httptest.Server apontado pela tabela de gifts (WithGiftResetHost).
func TestRegistry_GiftListEUse_HappyPath(t *testing.T) {
	var useBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/gift/list":
			_, _ = w.Write(zaiGiftBody("fiveHourResets", giftRecord(7, "2027-06-01 00:00:00", true)))
		case "/gift/use":
			_ = json.NewDecoder(r.Body).Decode(&useBody)
			_, _ = w.Write([]byte(`{"code":200,"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := NewRegistry(nil, WithGiftResetHost("api.z.ai", srv.URL+"/gift/list", srv.URL+"/gift/use"))

	gifts, err := r.ListGiftResets(context.Background(), "https://api.z.ai/v4", testKey)
	if err != nil {
		t.Fatalf("ListGiftResets: %v", err)
	}
	got, ok := gifts[domain.QuotaWindow5h]
	if !ok || got.RecordID != 7 {
		t.Fatalf("gift 5h = %+v (ok=%v), want recordId 7", got, ok)
	}

	if err := r.UseGiftReset(context.Background(), "https://api.z.ai/v4", testKey, domain.QuotaWindow5h, got.RecordID, got.GrantType); err != nil {
		t.Fatalf("UseGiftReset: %v", err)
	}
	if useBody["resetType"] != zaiGiftTypeFiveHour {
		t.Errorf("resetType = %v, want %v", useBody["resetType"], zaiGiftTypeFiveHour)
	}
	if id, ok := useBody["recordId"].(float64); !ok || int64(id) != 7 {
		t.Errorf("recordId = %v, want 7", useBody["recordId"])
	}
	if useBody["grantType"] != zaiGrantGlobal {
		t.Errorf("grantType = %v, want %v", useBody["grantType"], zaiGrantGlobal)
	}
	if rid, _ := useBody["requestId"].(string); len(rid) < 16 {
		t.Errorf("requestId curto/ausente: %q", rid)
	}
}

// TestRegistry_GiftUse_ProvedorRecusa: envelope de falha no consumo vira
// provider_error com a msg sanitizada.
func TestRegistry_GiftUse_ProvedorRecusa(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":400,"success":false,"msg":"reset already used"}`))
	}))
	defer srv.Close()

	r := NewRegistry(nil, WithGiftResetHost("api.z.ai", srv.URL+"/list", srv.URL+"/use"))
	err := r.UseGiftReset(context.Background(), "https://api.z.ai/v4", testKey, domain.QuotaWindowWeekly, 9, "GLOBAL")
	wantQuotaErr(t, err, domain.QuotaErrProvider)
}

// TestRegistry_GiftUse_MensalSemResetType: janela sem resetType falha antes
// de qualquer rede.
func TestRegistry_GiftUse_MensalSemResetType(t *testing.T) {
	r := NewRegistry(nil)
	if err := r.UseGiftReset(context.Background(), "https://api.z.ai/v4", testKey, domain.QuotaWindowMonthly, 1, ""); err == nil {
		t.Fatalf("mensal deve falhar sem reset bancado")
	}
}

// TestRegistry_Gift_HostSemLinha: host fora da tabela de gifts → not_supported.
func TestRegistry_Gift_HostSemLinha(t *testing.T) {
	r := NewRegistry(nil)
	_, err := r.ListGiftResets(context.Background(), "https://api.kimi.com/v1", testKey)
	wantQuotaErr(t, err, domain.QuotaErrNotSupported)
}
