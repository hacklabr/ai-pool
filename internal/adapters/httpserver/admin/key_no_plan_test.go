package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/adapters/postgres"
	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes da guarda do plano de código (#60): reativação manual, teste de chave
// (individual e test-all) e cadastro. Só o no_plan de leitura NOVA bloqueia.
// Fakes para a leitura de cota e para as escritas de estado — sem banco.
// =============================================================================

func noPlanErr() error {
	return &domain.QuotaError{Kind: domain.QuotaErrNoPlan, Source: "zai", Status: 200, Msg: "conta sem plano de código no provedor"}
}

// TestQuotaReadSaysNoPlan: só o erro classificado no_plan bloqueia — inclusive
// embrulhado; nil, rede, provedor, auth, formato, sem leitor e erro local não.
func TestQuotaReadSaysNoPlan(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil (fotografia ou sem serviço)", nil, false},
		{"no_plan", noPlanErr(), true},
		{"no_plan embrulhado", fmt.Errorf("quota: load key: %w", noPlanErr()), true},
		{"rede", &domain.QuotaError{Kind: domain.QuotaErrNetwork}, false},
		{"provedor", &domain.QuotaError{Kind: domain.QuotaErrProvider, Msg: "resposta vazia do provedor"}, false},
		{"auth", &domain.QuotaError{Kind: domain.QuotaErrAuthFailed}, false},
		{"formato", &domain.QuotaError{Kind: domain.QuotaErrMalformed}, false},
		{"sem leitor", &domain.QuotaError{Kind: domain.QuotaErrNotSupported}, false},
		{"erro local", errors.New("quota: decrypt key: kek antiga"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := quotaReadSaysNoPlan(c.err); got != c.want {
				t.Errorf("quotaReadSaysNoPlan(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// TestFreshQuotaError: sempre força leitura nova (force=true) e devolve o
// erro classificado; sem serviço injetado, nil (nada é bloqueado).
func TestFreshQuotaError(t *testing.T) {
	if err := freshQuotaError(context.Background(), nil, 1, 7); err != nil {
		t.Errorf("sem serviço: err = %v, want nil", err)
	}

	svc := &fakeKeyQuotaService{snap: sampleSnapshot()}
	if err := freshQuotaError(context.Background(), svc, 1, 7); err != nil {
		t.Errorf("fotografia: err = %v, want nil", err)
	}
	if svc.calls != 1 || !svc.force || svc.keyID != 7 || svc.orgID != 1 {
		t.Errorf("serviço: calls=%d force=%v key=%d org=%d, want 1, true, 7, 1", svc.calls, svc.force, svc.keyID, svc.orgID)
	}

	svc = &fakeKeyQuotaService{err: noPlanErr()}
	if err := freshQuotaError(context.Background(), svc, 1, 7); !quotaReadSaysNoPlan(err) {
		t.Errorf("no_plan: err = %v, want o erro no_plan", err)
	}
	if !svc.force {
		t.Error("a leitura da guarda tem de ser sempre forçada (force=true)")
	}
}

// TestApplyNoPlanGuard: 200 + no_plan vira auto_disabled + no_plan, sem data,
// com dica e mensagem próprias; 200 com qualquer outro resultado ativa como
// hoje; ações que não ativam (401/429/5xx) nunca são alteradas.
func TestApplyNoPlanGuard(t *testing.T) {
	until := time.Now().Add(time.Hour)
	enabled := string(domain.KeyStatusEnabled)
	disabled := string(domain.KeyStatusAutoDisabled)

	t.Run("200 + no_plan: não ativa", func(t *testing.T) {
		got := applyNoPlanGuard(enabled, "", nil, true, noPlanErr())
		if !got.blocked || got.newStatus != disabled || got.reason != domain.ReasonNoPlan || got.until != nil || !got.persist {
			t.Errorf("ação = %+v, want blocked auto_disabled no_plan até nil", got)
		}
		if got.hint != noPlanHint || got.message != msgTestNoPlan {
			t.Errorf("dica/mensagem = %q / %q", got.hint, got.message)
		}
		if !strings.Contains(got.message, "sem plano de código ativo no provedor") || !strings.Contains(got.message, "chave mantida desativada") {
			t.Errorf("mensagem inesperada: %q", got.message)
		}
	})

	for name, err := range map[string]error{
		"leitura normal": nil,
		"rede":           &domain.QuotaError{Kind: domain.QuotaErrNetwork},
		"sem leitor":     &domain.QuotaError{Kind: domain.QuotaErrNotSupported},
		"provedor":       &domain.QuotaError{Kind: domain.QuotaErrProvider},
		"erro local":     errors.New("quota: decrypt key: x"),
	} {
		t.Run("200 + "+name+": ativa como hoje", func(t *testing.T) {
			got := applyNoPlanGuard(enabled, "", nil, true, err)
			if got.blocked || got.newStatus != enabled || got.reason != "" || got.until != nil || !got.persist {
				t.Errorf("ação = %+v, want enabled como hoje", got)
			}
			if got.hint != "" || got.message != "" {
				t.Errorf("dica/mensagem deveriam ficar vazias: %q / %q", got.hint, got.message)
			}
		})
	}

	t.Run("401 + no_plan: mantém auth_failed", func(t *testing.T) {
		got := applyNoPlanGuard(disabled, domain.ReasonAuthFailed, nil, true, noPlanErr())
		if got.blocked || got.reason != domain.ReasonAuthFailed || got.newStatus != disabled {
			t.Errorf("ação = %+v, want auth_failed preservado", got)
		}
	})
	t.Run("429 + no_plan: mantém quota_exceeded e a data", func(t *testing.T) {
		got := applyNoPlanGuard(disabled, domain.ReasonQuotaExceeded, &until, true, noPlanErr())
		if got.blocked || got.reason != domain.ReasonQuotaExceeded || got.until != &until {
			t.Errorf("ação = %+v, want quota_exceeded com a data original", got)
		}
	})
	t.Run("5xx + no_plan: não persiste nada", func(t *testing.T) {
		got := applyNoPlanGuard("", "", nil, false, noPlanErr())
		if got.blocked || got.persist || got.newStatus != "" {
			t.Errorf("ação = %+v, want sem persistência", got)
		}
	})
}

// fakeReactivator registra a reativação pedida pelo force-enable.
type fakeReactivator struct {
	calls int
	orgID domain.OrganizationID
	keyID domain.ID
	err   error
}

func (f *fakeReactivator) Reactivate(_ context.Context, orgID domain.OrganizationID, keyID domain.ID) error {
	f.calls++
	f.orgID, f.keyID = orgID, keyID
	return f.err
}

// TestForceEnableWithGuard: no_plan recusa SEM tocar o repositório; rede,
// leitura normal, provedor sem leitor e ausência de serviço seguem como hoje
// (Reactivate chamado), e o erro do repositório é propagado.
func TestForceEnableWithGuard(t *testing.T) {
	t.Run("no_plan recusa sem reativar", func(t *testing.T) {
		repo := &fakeReactivator{}
		svc := &fakeKeyQuotaService{err: noPlanErr()}
		err := forceEnableWithGuard(context.Background(), svc, repo, 1, 7)
		if !errors.Is(err, errKeyNoPlan) {
			t.Errorf("err = %v, want errKeyNoPlan", err)
		}
		if repo.calls != 0 {
			t.Errorf("Reactivate chamado %d vezes, want 0", repo.calls)
		}
		if svc.calls != 1 || !svc.force {
			t.Errorf("leitura: calls=%d force=%v, want 1 e true", svc.calls, svc.force)
		}
	})

	for name, svc := range map[string]KeyQuotaService{
		"rede":           &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNetwork}},
		"sem leitor":     &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNotSupported}},
		"leitura normal": &fakeKeyQuotaService{snap: sampleSnapshot()},
		"sem serviço":    nil,
	} {
		t.Run(name+": reativa como hoje", func(t *testing.T) {
			repo := &fakeReactivator{}
			if err := forceEnableWithGuard(context.Background(), svc, repo, 1, 7); err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if repo.calls != 1 || repo.keyID != 7 || repo.orgID != 1 {
				t.Errorf("Reactivate: calls=%d key=%d org=%d, want 1, 7, 1", repo.calls, repo.keyID, repo.orgID)
			}
		})
	}

	t.Run("erro do repositório é propagado", func(t *testing.T) {
		repo := &fakeReactivator{err: postgres.ErrNotFound}
		err := forceEnableWithGuard(context.Background(), &fakeKeyQuotaService{snap: sampleSnapshot()}, repo, 1, 7)
		if !errors.Is(err, postgres.ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound (vai virar 404 no handler)", err)
		}
	})
}

// fakeTestStatusWriter registra o ApplyTestStatus do cadastro.
type fakeTestStatusWriter struct {
	calls  int
	ok     bool
	reason domain.KeyDisabledReason
	until  *time.Time
	hint   *string
	keyID  domain.ID
	err    error
}

func (f *fakeTestStatusWriter) ApplyTestStatus(_ context.Context, _ domain.OrganizationID, keyID domain.ID, ok bool, reason domain.KeyDisabledReason, until *time.Time, hint *string) error {
	f.calls++
	f.keyID, f.ok, f.reason, f.until, f.hint = keyID, ok, reason, until, hint
	return f.err
}

// TestGuardNewKeyNoPlan: no_plan no cadastro grava auto_disabled + no_plan +
// disabled_until NULL; os demais resultados (e a falha na gravação) deixam a
// chave ativa como hoje.
func TestGuardNewKeyNoPlan(t *testing.T) {
	t.Run("no_plan: nasce desativada, sem retorno", func(t *testing.T) {
		repo := &fakeTestStatusWriter{}
		status, blocked := guardNewKeyNoPlan(context.Background(), &fakeKeyQuotaService{err: noPlanErr()}, repo, 1, 9)
		if status != domain.KeyStatusAutoDisabled || !blocked {
			t.Errorf("status/blocked = %s/%v, want auto_disabled/true", status, blocked)
		}
		if repo.calls != 1 || repo.keyID != 9 || repo.ok || repo.reason != domain.ReasonNoPlan || repo.until != nil {
			t.Errorf("ApplyTestStatus = %+v, want 1 chamada ok=false no_plan até nil", repo)
		}
		if repo.hint == nil || *repo.hint != noPlanHint {
			t.Errorf("hint = %v, want %q", repo.hint, noPlanHint)
		}
	})

	for name, svc := range map[string]KeyQuotaService{
		"rede":           &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNetwork}},
		"sem leitor":     &fakeKeyQuotaService{err: &domain.QuotaError{Kind: domain.QuotaErrNotSupported}},
		"leitura normal": &fakeKeyQuotaService{snap: sampleSnapshot()},
		"sem serviço":    nil,
	} {
		t.Run(name+": ativa como hoje", func(t *testing.T) {
			repo := &fakeTestStatusWriter{}
			status, blocked := guardNewKeyNoPlan(context.Background(), svc, repo, 1, 9)
			if status != domain.KeyStatusEnabled || blocked || repo.calls != 0 {
				t.Errorf("status=%s blocked=%v writes=%d, want enabled/false/0", status, blocked, repo.calls)
			}
		})
	}

	t.Run("falha na gravação: fica ativa (o poller alcança)", func(t *testing.T) {
		repo := &fakeTestStatusWriter{err: errors.New("update failed")}
		status, blocked := guardNewKeyNoPlan(context.Background(), &fakeKeyQuotaService{err: noPlanErr()}, repo, 1, 9)
		if status != domain.KeyStatusEnabled || blocked || repo.calls != 1 {
			t.Errorf("status=%s blocked=%v writes=%d, want enabled/false/1", status, blocked, repo.calls)
		}
	})
}

// newNoPlanGuardApp monta o App com sessão de admin e o serviço de cota
// injetado — sem banco (a guarda recusa antes de qualquer escrita).
func newNoPlanGuardApp(t *testing.T, svc KeyQuotaService) http.Handler {
	t.Helper()
	store := &mockSessionStore{sess: &domain.Session{
		ID: "sess-guard", UserID: 1, OrgID: 1, Username: "admin",
		Role: domain.RoleAdmin, CSRFToken: "csrf-guard",
	}}
	a := NewApp(nil, store, nil, true, "")
	if svc != nil {
		a.SetKeyQuotaService(svc)
	}
	return a.Handler()
}

// TestForceEnableRoute_NoPlan_Recusa: POST /keys/{id}/force-enable com o
// provedor dizendo no_plan → 409 + envelope de erro com a mensagem em PT-BR,
// depois de UMA leitura forçada; nenhuma escrita acontece (não há banco).
func TestForceEnableRoute_NoPlan_Recusa(t *testing.T) {
	svc := &fakeKeyQuotaService{err: noPlanErr()}
	h := newNoPlanGuardApp(t, svc)

	req := httptest.NewRequest(http.MethodPost, "/api/web/admin/keys/7/force-enable", nil)
	req.AddCookie(&http.Cookie{Name: "aipp_sess", Value: "sess-guard"})
	req.AddCookie(&http.Cookie{Name: "aipp_csrf", Value: "csrf-guard"})
	req.Header.Set("X-CSRF-Token", "csrf-guard")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"code":"no_plan"`, "não tem plano de código ativo no provedor", "não é possível reativá-la"} {
		if !strings.Contains(body, want) {
			t.Errorf("resposta sem %q; body=%s", want, body)
		}
	}
	if svc.calls != 1 || !svc.force || svc.keyID != 7 {
		t.Errorf("leitura: calls=%d force=%v key=%d, want 1, true, 7", svc.calls, svc.force, svc.keyID)
	}
}
