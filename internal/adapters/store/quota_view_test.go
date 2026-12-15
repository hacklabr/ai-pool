package store

import (
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes da view em memória da última leitura de cota (RF-14). Rodar com -race.
// =============================================================================

func snapAt(keyID domain.ID, readAt time.Time, pct float64) domain.QuotaSnapshot {
	return domain.QuotaSnapshot{
		KeyID:   keyID,
		Source:  "zai",
		Windows: []domain.QuotaWindow{{Kind: domain.QuotaWindow5h, UsedPct: &pct}},
		ReadAt:  readAt,
	}
}

// TestMemoryQuotaView_PutGet valida guardar, ler e ausência de leitura.
func TestMemoryQuotaView_PutGet(t *testing.T) {
	v := NewMemoryQuotaView()
	if _, ok := v.Get(7); ok {
		t.Fatal("chave nunca lida deveria devolver ok=false")
	}

	now := time.Now()
	want := snapAt(7, now, 42)
	v.Put(want)

	got, ok := v.Get(7)
	if !ok {
		t.Fatal("esperava leitura para a chave 7")
	}
	if got.KeyID != 7 || !got.ReadAt.Equal(now) || len(got.Windows) != 1 || *got.Windows[0].UsedPct != 42 {
		t.Errorf("fotografia inesperada: %+v", got)
	}
}

// TestMemoryQuotaView_Outcomes valida o desfecho inclusive sem fotografia e a
// proteção contra uma tentativa antiga sobrescrever a mais recente.
func TestMemoryQuotaView_Outcomes(t *testing.T) {
	v := NewMemoryQuotaView()
	if _, ok := v.LastOutcome(7); ok {
		t.Fatal("chave sem tentativa deveria devolver ok=false")
	}

	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	v.PutOutcome(7, domain.QuotaOutcome{Kind: domain.QuotaErrNoPlan, At: at})
	got, ok := v.LastOutcome(7)
	if !ok || got.Kind != domain.QuotaErrNoPlan || !got.At.Equal(at) {
		t.Fatalf("outcome = (%+v, %v), want no_plan em %v", got, ok, at)
	}

	v.PutOutcome(7, domain.QuotaOutcome{At: at.Add(-time.Minute)})
	if got, _ := v.LastOutcome(7); got.Kind != domain.QuotaErrNoPlan || !got.At.Equal(at) {
		t.Errorf("outcome antigo não deveria substituir o atual: %+v", got)
	}

	at = at.Add(time.Minute)
	v.PutOutcome(7, domain.QuotaOutcome{At: at})
	got, ok = v.LastOutcome(7)
	if !ok || got.Kind != "" || !got.At.Equal(at) {
		t.Errorf("sucesso deveria substituir no_plan: (%+v, %v)", got, ok)
	}
	if _, ok := v.LastOutcome(8); ok {
		t.Error("outcome de uma chave não pode vazar para outra")
	}
}

// TestMemoryQuotaView_PutNaoVoltaNoTempo valida que Put só substitui por
// leitura não mais antiga (ReadAt maior ou igual).
func TestMemoryQuotaView_PutNaoVoltaNoTempo(t *testing.T) {
	v := NewMemoryQuotaView()
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	v.Put(snapAt(1, t0, 10))

	// Mais antiga: ignorada.
	v.Put(snapAt(1, t0.Add(-time.Minute), 99))
	if got, _ := v.Get(1); *got.Windows[0].UsedPct != 10 || !got.ReadAt.Equal(t0) {
		t.Errorf("leitura mais antiga não deveria substituir: %+v", got)
	}

	// Mesmo instante: substitui (empate vale a nova).
	v.Put(snapAt(1, t0, 55))
	if got, _ := v.Get(1); *got.Windows[0].UsedPct != 55 {
		t.Errorf("leitura com ReadAt igual deveria substituir: %+v", got)
	}

	// Mais recente: substitui.
	v.Put(snapAt(1, t0.Add(time.Minute), 70))
	if got, _ := v.Get(1); *got.Windows[0].UsedPct != 70 || !got.ReadAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("leitura mais recente deveria substituir: %+v", got)
	}

	// Outra chave é independente.
	if _, ok := v.Get(2); ok {
		t.Error("chave 2 não deveria ter leitura")
	}
}

// TestMemoryQuotaView_Concorrencia exercita Put/Get em paralelo (sem -race
// não prova nada; com -race detecta data races).
func TestMemoryQuotaView_Concorrencia(t *testing.T) {
	v := NewMemoryQuotaView()
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				keyID := domain.ID(i % 16)
				at := base.Add(time.Duration(i) * time.Millisecond)
				v.Put(snapAt(keyID, at, float64(g)))
				v.Get(keyID)
				v.PutOutcome(keyID, domain.QuotaOutcome{Kind: domain.QuotaErrNoPlan, At: at})
				v.LastOutcome(keyID)
			}
		}(g)
	}
	wg.Wait()

	// Ao final, cada chave tem EXATAMENTE a leitura mais recente escrita para
	// ela: o último i de cada goroutine que mapeia para a chave é 192+k (k<=7)
	// ou 176+k (k>=8), já que i varia de 0 a 199 e keyID = i % 16.
	for k := 0; k < 16; k++ {
		got, ok := v.Get(domain.ID(k))
		if !ok {
			t.Fatalf("chave %d sem leitura", k)
		}
		lastI := 192 + k
		if k >= 8 {
			lastI = 176 + k
		}
		wantAt := base.Add(time.Duration(lastI) * time.Millisecond)
		if !got.ReadAt.Equal(wantAt) {
			t.Errorf("chave %d: ReadAt %v, want %v (view voltou no tempo?)", k, got.ReadAt, wantAt)
		}
		outcome, ok := v.LastOutcome(domain.ID(k))
		if !ok || outcome.Kind != domain.QuotaErrNoPlan || !outcome.At.Equal(wantAt) {
			t.Errorf("chave %d: outcome (%+v, %v), want no_plan em %v", k, outcome, ok, wantAt)
		}
	}
}
