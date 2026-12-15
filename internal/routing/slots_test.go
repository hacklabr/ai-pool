package routing

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do KeySlots — vaga por chave e fila de espera (RF-21, issue #67).
//
// Tudo em memória; os temporizadores (sondagem, teto) são reais, com folga
// nas janelas para o detector de corrida não os tornarem flaky. Ocupação que
// expira pelo tempo (level 0) usa o relógio injetável.
// =============================================================================

const (
	slotsProvider = domain.ID(7)
	slotsKey1     = domain.ID(1)
	slotsKey2     = domain.ID(2)
	// slotsRefusal é a recusa original guardada — tem de voltar intacta.
	slotsRefusal = `{"error":{"message":"You've reached your concurrent request limit.","code":"1302"}}`
)

// acquireResult captura o retorno de um Acquire em goroutine.
type acquireResult struct {
	release func()
	waited  time.Duration
	err     error
}

// acquireAsync roda Acquire em goroutine e devolve o canal do resultado.
func acquireAsync(ctx context.Context, s *KeySlots, keyID domain.ID, waitCap time.Duration) <-chan acquireResult {
	out := make(chan acquireResult, 1)
	go func() {
		release, waited, err := s.Acquire(ctx, keyID, slotsProvider, waitCap)
		out <- acquireResult{release: release, waited: waited, err: err}
	}()
	return out
}

// waitResult lê o resultado com timeout (falha o teste em vez de travar).
func waitResult(t *testing.T, ch <-chan acquireResult, within time.Duration) acquireResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(within):
		t.Fatalf("Acquire não retornou em %v", within)
		return acquireResult{}
	}
}

// assertNotReturned confere que o espera continua na fila após a janela dada.
func assertNotReturned(t *testing.T, ch <-chan acquireResult, s *KeySlots, keyID domain.ID, window time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("Acquire retornou antes da hora: %+v", r)
	case <-time.After(window):
	}
	if got := s.Waiters(keyID); got != 1 {
		t.Fatalf("Waiters(%d) = %d durante a espera, want 1", keyID, got)
	}
}

// anyWaiters é quantos esperas há na fila "qualquer chave" do provedor.
func anyWaiters(s *KeySlots, providerID domain.ID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.providerLocked(providerID).any)
}

// TestKeySlots_AffinityWaiterServedBySameKeyOnRelease (a): a chave está
// ocupada; quem chega espera na FILA DA CHAVE e é atendido por ela — sem
// sondagem, sem teto — quando a liberação abre a vaga (inflight cai abaixo do
// level). O em-voo passa a contar o espera.
func TestKeySlots_AffinityWaiterServedBySameKeyOnRelease(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()

	release1, _, err := s.Acquire(ctx, slotsKey1, slotsProvider, 0)
	if err != nil {
		t.Fatalf("primeiro Acquire: %v", err)
	}
	// Recusa com as nossas em-voo: level 1 — a ocupação só termina quando
	// inflight cair abaixo de 1 (hold longo: a sondagem não pode salvar).
	s.MarkSaturated(slotsKey1, slotsProvider, 1, 429, []byte(slotsRefusal), time.Hour)
	if !s.IsSaturated(slotsKey1) {
		t.Fatal("chave deveria estar ocupada após MarkSaturated")
	}

	waiter := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	assertNotReturned(t, waiter, s, slotsKey1, 150*time.Millisecond)

	release1()
	got := waitResult(t, waiter, time.Second)
	if got.err != nil {
		t.Fatalf("espera atendido com err = %v, want nil", got.err)
	}
	if got.release == nil {
		t.Fatal("espera atendido sem release")
	}
	if got.waited < 100*time.Millisecond {
		t.Errorf("waited = %v, want ≥ 100ms (esperou a vaga)", got.waited)
	}
	if n := s.Inflight(slotsKey1); n != 1 {
		t.Errorf("Inflight = %d após o espera tomar a vaga, want 1", n)
	}
	if s.IsSaturated(slotsKey1) {
		t.Error("ocupação deveria ter terminado com a vaga real (inflight < level)")
	}
	if n := s.Waiters(slotsKey1); n != 0 {
		t.Errorf("Waiters = %d, want 0 (fila esvaziou)", n)
	}

	// (h) release idempotente: a segunda chamada não decrementa de novo.
	got.release()
	got.release()
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d após release duas vezes, want 0 (idempotente)", n)
	}
}

// TestKeySlots_ReleaseWakesOneWaiterPerDecrement: com dois espera na fila,
// uma liberação acorda UM (FIFO); a segunda só sai na próxima liberação — ou
// na sondagem, que aqui é longa o bastante para não interferir.
func TestKeySlots_ReleaseWakesOneWaiterPerDecrement(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	release1, _, _ := s.Acquire(ctx, slotsKey1, slotsProvider, 0)
	release2, _, _ := s.Acquire(ctx, slotsKey1, slotsProvider, 0)
	s.MarkSaturated(slotsKey1, slotsProvider, 2, 429, []byte(slotsRefusal), time.Hour)

	w1 := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	w2 := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	time.Sleep(50 * time.Millisecond)
	if n := s.Waiters(slotsKey1); n != 2 {
		t.Fatalf("Waiters = %d, want 2", n)
	}

	// Primeira liberação: inflight 2 → 1 < level 2 → ocupação termina e
	// acorda UM espera — o primeiro da fila (qual goroutine entrou primeiro
	// é decisão do escalonador; o teste lê de qualquer um dos dois).
	release1()
	var first acquireResult
	var remaining <-chan acquireResult
	select {
	case first = <-w1:
		remaining = w2
	case first = <-w2:
		remaining = w1
	case <-time.After(time.Second):
		t.Fatal("liberação não acordou nenhum espera")
	}
	if first.err != nil {
		t.Fatalf("primeiro espera: err = %v", first.err)
	}
	// O segundo continua na fila: ninguém mais liberou e a sondagem é longa.
	assertNotReturned(t, remaining, s, slotsKey1, 100*time.Millisecond)

	release2()
	second := waitResult(t, remaining, time.Second)
	if second.err != nil {
		t.Fatalf("segundo espera: err = %v", second.err)
	}
	first.release()
	second.release()
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d no fim, want 0", n)
	}
}

// TestKeySlots_WaitAnyWakesOnReleaseOnAnyKey (b): a fila "qualquer chave" do
// provedor acorda com uma liberação em qualquer chave do provedor que não
// tenha espera próprio.
func TestKeySlots_WaitAnyWakesOnReleaseOnAnyKey(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	// Chave 1 ocupada (é o que põe a sessão nova na fila do provedor); a
	// sondagem do provedor é longa — só a liberação pode acordar.
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)
	if anyWaiters(s, slotsProvider) != 0 {
		t.Fatal("fila do provedor deveria começar vazia")
	}

	done := make(chan error, 1)
	go func() { done <- s.WaitAny(ctx, slotsProvider, 2*time.Second) }()
	time.Sleep(50 * time.Millisecond)
	if n := anyWaiters(s, slotsProvider); n != 1 {
		t.Fatalf("fila do provedor = %d, want 1", n)
	}

	// Liberação em OUTRA chave do provedor (sem espera próprio na chave).
	release, _, _ := s.Acquire(ctx, slotsKey2, slotsProvider, 0)
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitAny: err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitAny não acordou com a liberação em outra chave do provedor")
	}
	if n := anyWaiters(s, slotsProvider); n != 0 {
		t.Errorf("fila do provedor = %d após acordar, want 0", n)
	}
}

// TestKeySlots_SaturatedAcquireDoesNotReturnWithoutSignal (c): enquanto a
// chave está ocupada, nenhum Acquire retorna sem vaga, sondagem ou teto —
// aqui, com hold longo e sem liberação, nada acontece na janela.
func TestKeySlots_SaturatedAcquireDoesNotReturnWithoutSignal(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)
	waiter := acquireAsync(ctx, s, slotsKey1, 300*time.Millisecond)
	assertNotReturned(t, waiter, s, slotsKey1, 150*time.Millisecond)
	// Sem sinal algum, o espera só sai pelo teto (com a recusa original) — e
	// a fila fica vazia: nenhuma goroutine vaza.
	if r := waitResult(t, waiter, 2*time.Second); !errors.Is(r.err, domain.ErrKeyWaitExhausted) {
		t.Fatalf("err = %v, want ErrKeyWaitExhausted no teto", r.err)
	}
	if n := s.Waiters(slotsKey1); n != 0 {
		t.Errorf("Waiters = %d após o teto, want 0", n)
	}
}

// TestKeySlots_WaitCapExhaustedRelaysOriginalRefusal (d): estourado o teto,
// o erro é ErrKeyWaitExhausted e carrega a recusa ORIGINAL (status e corpo)
// guardada para a chave; o espera sai da fila.
func TestKeySlots_WaitCapExhaustedRelaysOriginalRefusal(t *testing.T) {
	s := NewKeySlots()
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)

	start := time.Now()
	release, waited, err := s.Acquire(context.Background(), slotsKey1, slotsProvider, 40*time.Millisecond)
	if !errors.Is(err, domain.ErrKeyWaitExhausted) {
		t.Fatalf("err = %v, want ErrKeyWaitExhausted", err)
	}
	if release != nil {
		t.Error("Acquire no teto não deveria devolver release")
	}
	if waited < 30*time.Millisecond || time.Since(start) > time.Second {
		t.Errorf("waited = %v, want ≈ teto (40ms)", waited)
	}
	var exhausted *domain.WaitExhaustedError
	if !errors.As(err, &exhausted) {
		t.Fatalf("err = %#v, want *domain.WaitExhaustedError", err)
	}
	if exhausted.KeyID != slotsKey1 || exhausted.StatusCode != 429 || string(exhausted.Body) != slotsRefusal {
		t.Errorf("recusa carregada = {%d %d %q}, want a original {%d 429 %q}",
			exhausted.KeyID, exhausted.StatusCode, exhausted.Body, slotsKey1, slotsRefusal)
	}
	if n := s.Waiters(slotsKey1); n != 0 {
		t.Errorf("Waiters = %d após o teto, want 0", n)
	}
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d após o teto, want 0 (ninguém tomou vaga)", n)
	}

	// Teto zero: não espera — estoura na hora com a mesma recusa.
	_, _, err = s.Acquire(context.Background(), slotsKey1, slotsProvider, 0)
	if !errors.Is(err, domain.ErrKeyWaitExhausted) {
		t.Fatalf("teto 0: err = %v, want ErrKeyWaitExhausted", err)
	}
}

// TestKeySlots_ContextCancelledWhileWaiting (e): contexto cancelado durante a
// espera → ctx.Err() EXATO (sem wrap) e o espera sai da fila — nenhum
// vazamento: a fila termina vazia e nenhum wake posterior encontra alguém.
func TestKeySlots_ContextCancelledWhileWaiting(t *testing.T) {
	s := NewKeySlots()
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)
	ctx, cancel := context.WithCancel(context.Background())

	waiter := acquireAsync(ctx, s, slotsKey1, time.Hour)
	assertNotReturned(t, waiter, s, slotsKey1, 50*time.Millisecond)

	cancel()
	got := waitResult(t, waiter, time.Second)
	if got.err != context.Canceled {
		t.Fatalf("err = %#v, want exatamente context.Canceled (sem wrap)", got.err)
	}
	if got.release != nil {
		t.Error("Acquire cancelado não deveria devolver release")
	}
	if n := s.Waiters(slotsKey1); n != 0 {
		t.Errorf("Waiters = %d após cancelamento, want 0", n)
	}
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d após cancelamento, want 0", n)
	}

	// O mesmo na fila "qualquer chave".
	s.MarkSaturated(slotsKey2, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.WaitAny(ctx2, slotsProvider, time.Hour) }()
	time.Sleep(50 * time.Millisecond)
	cancel2()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("WaitAny: err = %#v, want exatamente context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitAny não retornou com o contexto cancelado")
	}
	if n := anyWaiters(s, slotsProvider); n != 0 {
		t.Errorf("fila do provedor = %d após cancelamento, want 0", n)
	}
}

// TestKeySlots_ProbeWakesOneWaiterWhenLevelZero (f): cliente externo usando a
// mesma chave (level 0 — nenhuma liberação nossa vai acontecer): a cada hold
// UM espera é acordado para sondar — o primeiro sai sem sinal de vaga, o
// segundo espera o hold seguinte.
func TestKeySlots_ProbeWakesOneWaiterWhenLevelZero(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	const hold = 120 * time.Millisecond
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), hold)

	w1 := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	w2 := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	time.Sleep(30 * time.Millisecond)
	if n := s.Waiters(slotsKey1); n != 2 {
		t.Fatalf("Waiters = %d, want 2", n)
	}

	// Antes do hold, ninguém sai (a janela cobre um terço do hold).
	select {
	case r := <-w1:
		t.Fatalf("espera saiu antes do hold: %+v", r)
	case r := <-w2:
		t.Fatalf("espera saiu antes do hold: %+v", r)
	case <-time.After(hold / 3):
	}

	// No primeiro hold, exatamente um sai (sem nenhuma liberação).
	var first acquireResult
	var remaining <-chan acquireResult
	select {
	case first = <-w1:
		remaining = w2
	case first = <-w2:
		remaining = w1
	case <-time.After(2 * time.Second):
		t.Fatal("sondagem não acordou nenhum espera")
	}
	if first.err != nil {
		t.Fatalf("primeiro espera: err = %v", first.err)
	}
	if n := s.Inflight(slotsKey1); n != 1 {
		t.Errorf("Inflight = %d após a primeira sondagem, want 1 (UM espera por hold)", n)
	}
	if n := s.Waiters(slotsKey1); n != 1 {
		t.Errorf("Waiters = %d após a primeira sondagem, want 1", n)
	}
	// O segundo sai só no hold seguinte.
	assertNotReturned(t, remaining, s, slotsKey1, hold/3)
	other := waitResult(t, remaining, 2*time.Second)
	if other.err != nil {
		t.Fatalf("segundo espera: err = %v", other.err)
	}
	if other.waited < hold {
		t.Errorf("segundo espera waited = %v, want ≥ hold (%v)", other.waited, hold)
	}
	first.release()
	other.release()
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d no fim, want 0", n)
	}
}

// TestKeySlots_ReleaseWithoutSaturationStillWakesWaiter: "em todo
// decremento acorda um espera" — mesmo com a ocupação já encerrada (ou
// expirada), uma liberação na chave tira o próximo da fila.
func TestKeySlots_ReleaseWithoutSaturationStillWakesWaiter(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)
	// Uma requisição em curso que não contava no level (chegou antes da
	// recusa): a liberação dela acorda o espera mesmo sem encerrar a
	// ocupação pelo level.
	s.mu.Lock()
	s.keyLocked(slotsKey1, slotsProvider).inflight = 1
	s.mu.Unlock()
	waiter := acquireAsync(ctx, s, slotsKey1, 2*time.Second)
	assertNotReturned(t, waiter, s, slotsKey1, 50*time.Millisecond)
	s.release(slotsKey1)
	got := waitResult(t, waiter, time.Second)
	if got.err != nil {
		t.Fatalf("espera: err = %v, want nil (acordado pela liberação)", got.err)
	}
	got.release()
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d, want 0", n)
	}
}

// TestKeySlots_LevelZeroExpiresByHold_LevelAboveZeroByRelease: a ocupação
// com level 0 vale pelo hold (relógio injetado) e expira sem sinal; com
// level > 0 ela não expira — só a liberação abaixo do level a encerra.
func TestKeySlots_LevelZeroExpiresByHold_LevelAboveZeroByRelease(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s := NewKeySlots(WithSlotsClock(func() time.Time { return now }))
	ctx := context.Background()

	// level 0 (cliente externo): vale 5s.
	s.MarkSaturated(slotsKey2, slotsProvider, 0, 429, []byte(slotsRefusal), 5*time.Second)
	now = now.Add(4 * time.Second)
	if !s.IsSaturated(slotsKey2) {
		t.Error("level 0: dentro do hold deveria seguir ocupada")
	}
	now = now.Add(2 * time.Second)
	if s.IsSaturated(slotsKey2) {
		t.Error("level 0: expirado o hold deveria voltar a ser candidata")
	}
	if got := s.saturatedCount(); got != 0 {
		t.Errorf("saturatedCount = %d após expirar, want 0 (encerrada na passagem)", got)
	}

	// level 1 (nossas em-voo): não expira; a liberação encerra.
	release, _, _ := s.Acquire(ctx, slotsKey1, slotsProvider, 0)
	if !s.MarkSaturated(slotsKey1, slotsProvider, 1, 429, []byte(slotsRefusal), 5*time.Second) {
		t.Error("MarkSaturated deveria reportar que a chave ENTROU em ocupação (borda)")
	}
	now = now.Add(time.Hour)
	if !s.IsSaturated(slotsKey1) {
		t.Error("level 1: não expira pelo tempo enquanto a vaga não abre")
	}
	if s.MarkSaturated(slotsKey1, slotsProvider, 1, 403, []byte("de novo"), 5*time.Second) {
		t.Error("recusa repetida dentro da ocupação não deveria reportar borda")
	}
	release()
	if s.IsSaturated(slotsKey1) {
		t.Error("level 1: liberação abaixo do level deveria encerrar a ocupação")
	}
}

// TestKeySlots_HoldDisabledDoesNotOccupy: hold <= 0 é o resfriamento
// desligado da #66 — a recusa fica registrada (para o repasse) mas a chave
// não fica ocupada e ninguém espera.
func TestKeySlots_HoldDisabledDoesNotOccupy(t *testing.T) {
	s := NewKeySlots()
	if s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(slotsRefusal), 0) {
		t.Error("sem hold não há borda de ocupação")
	}
	if s.IsSaturated(slotsKey1) {
		t.Error("sem hold a chave não deveria ficar ocupada")
	}
	release, waited, err := s.Acquire(context.Background(), slotsKey1, slotsProvider, time.Hour)
	if err != nil || waited != 0 || release == nil {
		t.Fatalf("Acquire = (%v, %v, %v), want (release, 0, nil) — sem espera", release != nil, waited, err)
	}
	release()
}

// TestKeySlots_RefusalBodyIsTruncatedTo4KB: a recusa guardada carrega no
// máximo 4 KB do corpo (o mesmo teto do detector).
func TestKeySlots_RefusalBodyIsTruncatedTo4KB(t *testing.T) {
	s := NewKeySlots()
	long := strings.Repeat("x", refusalBodyMaxBytes+100)
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 429, []byte(long), time.Hour)
	s.mu.Lock()
	stored := s.keyLocked(slotsKey1, slotsProvider).refusalBody
	s.mu.Unlock()
	if len(stored) != refusalBodyMaxBytes {
		t.Errorf("corpo guardado = %d bytes, want %d", len(stored), refusalBodyMaxBytes)
	}
}

// TestKeySlots_WaitAnyCapRelaysLatestProviderRefusal: a fila "qualquer
// chave" sem sinal estoura no teto com a recusa mais recente do provedor.
func TestKeySlots_WaitAnyCapRelaysLatestProviderRefusal(t *testing.T) {
	s := NewKeySlots()
	s.MarkSaturated(slotsKey1, slotsProvider, 0, 403, []byte("primeira"), time.Hour)
	s.MarkSaturated(slotsKey2, slotsProvider, 0, 429, []byte(slotsRefusal), time.Hour)

	err := s.WaitAny(context.Background(), slotsProvider, 30*time.Millisecond)
	var exhausted *domain.WaitExhaustedError
	if !errors.As(err, &exhausted) || !errors.Is(err, domain.ErrKeyWaitExhausted) {
		t.Fatalf("err = %#v, want WaitExhaustedError", err)
	}
	if exhausted.KeyID != slotsKey2 || exhausted.StatusCode != 429 || string(exhausted.Body) != slotsRefusal {
		t.Errorf("recusa carregada = {%d %d %q}, want a mais recente do provedor {%d 429}",
			exhausted.KeyID, exhausted.StatusCode, exhausted.Body, slotsKey2)
	}
	if n := anyWaiters(s, slotsProvider); n != 0 {
		t.Errorf("fila do provedor = %d após o teto, want 0", n)
	}
	// Teto zero: não espera.
	if err := s.WaitAny(context.Background(), slotsProvider, 0); !errors.Is(err, domain.ErrKeyWaitExhausted) {
		t.Errorf("teto 0: err = %v, want ErrKeyWaitExhausted", err)
	}
}

// TestKeySlots_UnknownKeyReadsZero: leituras de chave desconhecida são zero
// (o painel lista chaves que ainda nunca foram usadas).
func TestKeySlots_UnknownKeyReadsZero(t *testing.T) {
	s := NewKeySlots()
	if s.Inflight(99) != 0 || s.Waiters(99) != 0 || s.IsSaturated(99) {
		t.Errorf("chave desconhecida: Inflight = %d Waiters = %d Saturated = %v, want 0/0/false",
			s.Inflight(99), s.Waiters(99), s.IsSaturated(99))
	}
}

// TestKeySlots_ConcurrentAcquireReleaseCountsExactly: sob corrida, o em-voo
// termina em zero e a contagem nunca fica negativa (detector de corrida).
func TestKeySlots_ConcurrentAcquireReleaseCountsExactly(t *testing.T) {
	s := NewKeySlots()
	ctx := context.Background()
	const goroutines = 32
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, _, err := s.Acquire(ctx, slotsKey1, slotsProvider, 0)
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			release()
		}()
	}
	wg.Wait()
	if n := s.Inflight(slotsKey1); n != 0 {
		t.Errorf("Inflight = %d após tudo liberar, want 0", n)
	}
	if n := s.Waiters(slotsKey1); n != 0 {
		t.Errorf("Waiters = %d, want 0", n)
	}
}
