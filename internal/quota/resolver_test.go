package quota

import (
	"context"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Resolver (RF-15) — adapter do Service para routing.QuotaResetResolver, com
// as mesmas fontes falsas do serviço.
// =============================================================================

func tptr(t time.Time) *time.Time { return &t }

// TestResolver_LatestResetWins: entre as janelas esgotadas vale a renovação
// mais tardia; janela não esgotada não entra. A leitura é nova (não a view) e
// passa por decifragem — nunca devolve número sem ter lido.
func TestResolver_LatestResetWins(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
	first := e.now.Add(1 * time.Hour)
	latest := e.now.Add(48 * time.Hour)
	e.reader.snap = &domain.QuotaSnapshot{Source: "kimi", Windows: []domain.QuotaWindow{
		{Kind: domain.QuotaWindow5h, UsedPct: fp(100), ResetAt: tptr(first)},
		{Kind: domain.QuotaWindowWeekly, UsedPct: fp(100), ResetAt: tptr(latest)},
		// Mensal com folga: mesmo renovando depois, não está esgotada.
		{Kind: domain.QuotaWindowMonthly, UsedPct: fp(60), ResetAt: tptr(e.now.Add(20 * 24 * time.Hour))},
	}}

	got, ok := NewResolver(e.svc).ResolveExhaustedReset(context.Background(), testOrg, testKeyID)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if !got.Equal(latest) {
		t.Errorf("reset = %v, want a renovação mais tardia %v", got, latest)
	}
	if e.reader.calls != 1 || e.dec.calls != 1 {
		t.Errorf("leitura nova esperada: reader=%d decryptor=%d, want 1 e 1", e.reader.calls, e.dec.calls)
	}
}

// TestResolver_ReadError_NoReset: qualquer falha de leitura (auth recusada,
// chave não carregada, provedor sem leitor, resposta não reconhecida) vira
// ok=false — nunca uma data inventada.
func TestResolver_ReadError_NoReset(t *testing.T) {
	ctx := context.Background()

	t.Run("auth_recusada", func(t *testing.T) {
		e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
		e.reader.err = &domain.QuotaError{Kind: domain.QuotaErrAuthFailed, Source: "zai", Status: 401}
		if got, ok := NewResolver(e.svc).ResolveExhaustedReset(ctx, testOrg, testKeyID); ok || !got.IsZero() {
			t.Errorf("got (%v, %v), want (zero, false)", got, ok)
		}
	})
	t.Run("chave_nao_carregada", func(t *testing.T) {
		e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
		e.keys.err = context.DeadlineExceeded
		if _, ok := NewResolver(e.svc).ResolveExhaustedReset(ctx, testOrg, testKeyID); ok {
			t.Error("chave não carregada deveria devolver ok=false")
		}
	})
	t.Run("provedor_sem_leitor", func(t *testing.T) {
		e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
		e.reader.supports = false
		if _, ok := NewResolver(e.svc).ResolveExhaustedReset(ctx, testOrg, testKeyID); ok {
			t.Error("provedor sem leitor deveria devolver ok=false")
		}
		if e.dec.calls != 0 || e.reader.calls != 0 {
			t.Errorf("sem leitor não decifra nem chama rede: decryptor=%d reader=%d", e.dec.calls, e.reader.calls)
		}
	})
	t.Run("resposta_nao_reconhecida", func(t *testing.T) {
		e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
		e.reader.snap = nil // leitor que devolve (nil, nil)
		if _, ok := NewResolver(e.svc).ResolveExhaustedReset(ctx, testOrg, testKeyID); ok {
			t.Error("resposta não reconhecida deveria devolver ok=false")
		}
	})
}

// TestResolver_NoExhaustedWindow_NoReset: sem janela em 100%, não há data.
func TestResolver_NoExhaustedWindow_NoReset(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
	e.reader.snap = &domain.QuotaSnapshot{Windows: []domain.QuotaWindow{
		{Kind: domain.QuotaWindow5h, UsedPct: fp(99.9), ResetAt: tptr(e.now.Add(time.Hour))},
		{Kind: domain.QuotaWindowWeekly, UsedPct: nil, ResetAt: tptr(e.now.Add(time.Hour))},
	}}
	if _, ok := NewResolver(e.svc).ResolveExhaustedReset(context.Background(), testOrg, testKeyID); ok {
		t.Error("sem janela esgotada deveria devolver ok=false")
	}
}

// TestResolver_UsesServiceClock: a renovação é avaliada contra o relógio
// injetado no serviço — janela que já renovou não bloqueia mais.
func TestResolver_UsesServiceClock(t *testing.T) {
	e := newTestEnv(t, Config{ReadTimeout: 5 * time.Second, SnapshotTTL: cfgDefaultTTL}, false)
	e.reader.snap = &domain.QuotaSnapshot{Windows: []domain.QuotaWindow{
		{Kind: domain.QuotaWindow5h, UsedPct: fp(100), ResetAt: tptr(e.now.Add(time.Hour))},
	}}
	r := NewResolver(e.svc)
	if _, ok := r.ResolveExhaustedReset(context.Background(), testOrg, testKeyID); !ok {
		t.Fatal("renovação futura deveria valer")
	}
	e.now = e.now.Add(2 * time.Hour) // o relógio do serviço passa da renovação
	if _, ok := r.ResolveExhaustedReset(context.Background(), testOrg, testKeyID); ok {
		t.Error("renovação no passado deveria ser ignorada")
	}
}

// TestResolver_NilService_NoPanic: adapter sem serviço é no-op.
func TestResolver_NilService_NoPanic(t *testing.T) {
	var nilResolver *Resolver
	if _, ok := nilResolver.ResolveExhaustedReset(context.Background(), testOrg, testKeyID); ok {
		t.Error("resolver nil deveria devolver ok=false")
	}
	if _, ok := NewResolver(nil).ResolveExhaustedReset(context.Background(), testOrg, testKeyID); ok {
		t.Error("serviço nil deveria devolver ok=false")
	}
}
