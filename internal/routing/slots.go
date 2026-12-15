package routing

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/observability"
)

// =============================================================================
// KeySlots — vaga por chave e fila de espera (RF-21, issue #67, ADR-0020).
//
// Estado em processo, por chave (um mutex basta para ~30 usuários):
//
//   - inflight: requisições em curso, do envio ao fim da resposta (stream
//     incluído — o provedor conta a vaga até o último evento).
//   - ocupação (saturated): reativa — nasce de uma recusa de concorrência do
//     provedor (MarkSaturated) e guarda level (em-voo no momento da recusa),
//     since, a recusa ORIGINAL (status + corpo até 4 KB) e hold (quanto tempo
//     vale sem sinal de vaga; também o intervalo da sondagem).
//   - fila FIFO por chave (afinidade espera na própria chave) e fila
//     "qualquer chave" por provedor (sessão nova com todas ocupadas).
//
// Quando a ocupação termina:
//
//   - level > 0 (a recusa veio das nossas em-voo): quando uma liberação deixa
//     inflight abaixo do level — a vaga real abriu;
//   - level = 0 (cliente externo usando a mesma chave — nenhuma liberação
//     nossa vai acontecer): pelo tempo — hold sem novo sinal; depois disso a
//     chave volta a ser candidata e, se o provedor recusar de novo, é
//     reocupada na hora ("a primeira rajada reaprende"). É também o que
//     sustenta o resfriamento da #66 com a fila desligada: sem Acquire o
//     em-voo é sempre 0.
//
// Regras de espera (Acquire/WaitAny): a requisição só é despachada por (a)
// vaga — toda liberação acorda UM espera da fila da chave, ou, sem espera na
// chave, UM da fila "qualquer chave" do provedor; (b) sondagem — a cada hold
// UM espera da chave ocupada é acordado para sondar (o mesmo hold paceia a
// re-resolução da fila do provedor); (c) teto — ErrKeyWaitExhausted com a
// recusa original; (d) contexto — ctx.Err() sem wrap (#43). Nenhuma goroutine
// periódica própria: os temporizadores vivem dentro de quem espera.
//
// Métricas: aipp_key_inflight/aipp_key_waiters por provedor (soma das chaves)
// são fixadas a cada mudança; o slug do provedor é aprendido em NoteProvider
// (o motor o informa a cada resolução — sem I/O aqui). Logs: key_id apenas.
// =============================================================================

// Compile-time: o KeySlots satisfaz as duas portas do domínio.
var (
	_ domain.SlotLimiter      = (*KeySlots)(nil)
	_ domain.KeyOccupancyView = (*KeySlots)(nil)
)

// refusalBodyMaxBytes é o tanto do corpo da recusa guardado por chave — o
// mesmo teto do detector e de readErrorBody (o chain só carrega 4 KB).
const refusalBodyMaxBytes = concurrencyBodyMaxBytes

// slotWaiter é um lugar numa fila: acorda por um envio único no canal
// (buffer 1 — cada espera é acordado no máximo uma vez e sai da fila ao acordar).
type slotWaiter struct {
	ch chan struct{}
}

func newSlotWaiter() *slotWaiter { return &slotWaiter{ch: make(chan struct{}, 1)} }

// wake acorda o espera (não bloqueia).
func (w *slotWaiter) wake() {
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// keySlot é o estado de ocupação de uma chave.
type keySlot struct {
	id         domain.ID
	providerID domain.ID
	inflight   int
	waiters    []*slotWaiter // FIFO

	// Ocupação reativa.
	saturated     bool
	level         int // em-voo no momento da recusa (0 = cliente externo)
	since         time.Time
	until         time.Time // since + hold: até quando vale sem sinal (só level 0)
	nextProbe     time.Time // quando o próximo espera pode sondar
	hold          time.Duration
	refusalStatus int    // recusa ORIGINAL: status
	refusalBody   []byte // recusa ORIGINAL: corpo até refusalBodyMaxBytes
}

// held reporta se a chave está ocupada EM now. Ocupação com level 0 expirada
// (now >= until) é encerrada na passagem — a chave volta a ser candidata.
// Mutex seguro.
func (k *keySlot) held(now time.Time) bool {
	if !k.saturated {
		return false
	}
	if k.level > 0 || now.Before(k.until) {
		return true
	}
	k.saturated = false
	return false
}

// providerSlots é o estado por provedor: a fila "qualquer chave" e o que ela
// precisa para re-resolver sem depender de liberação (chaves ocupadas por
// cliente externo não liberam nunca).
type providerSlots struct {
	slug string // para as métricas (NoteProvider)
	any  []*slotWaiter

	recheck     time.Duration // intervalo de re-resolução da fila (= hold da última recusa)
	nextRecheck time.Time     // quando UM espera do provedor pode re-resolver

	// lastRefusalKey é a chave da recusa mais recente do provedor — a recusa
	// carregada quando a fila "qualquer chave" estoura o teto.
	lastRefusalKey domain.ID
}

// KeySlots implementa domain.SlotLimiter e domain.KeyOccupancyView.
type KeySlots struct {
	mu        sync.Mutex
	keys      map[domain.ID]*keySlot
	providers map[domain.ID]*providerSlots
	now       func() time.Time
	logger    *slog.Logger
}

// SlotsOption configura o KeySlots no construtor.
type SlotsOption func(*KeySlots)

// WithSlotsClock injeta um clock (testes determinísticos; o motor compartilha
// o seu para a ocupação expirar no mesmo relógio).
func WithSlotsClock(now func() time.Time) SlotsOption {
	return func(s *KeySlots) {
		if now != nil {
			s.now = now
		}
	}
}

// WithSlotsLogger injeta o logger do main (nunca slog.Default()). nil = sem log.
func WithSlotsLogger(l *slog.Logger) SlotsOption {
	return func(s *KeySlots) { s.logger = l }
}

// NewKeySlots cria o controle de vagas. Sem logger, nada é registrado — o
// pacote nunca recorre ao slog.Default() (fora do SanitizingHandler).
func NewKeySlots(opts ...SlotsOption) *KeySlots {
	s := &KeySlots{
		keys:      make(map[domain.ID]*keySlot),
		providers: make(map[domain.ID]*providerSlots),
		now:       time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// keyLocked devolve (criando se preciso) o estado da chave. Mutex seguro.
func (s *KeySlots) keyLocked(keyID, providerID domain.ID) *keySlot {
	k, ok := s.keys[keyID]
	if !ok {
		k = &keySlot{id: keyID, providerID: providerID}
		s.keys[keyID] = k
	}
	return k
}

// providerLocked devolve (criando se preciso) o estado do provedor.
func (s *KeySlots) providerLocked(providerID domain.ID) *providerSlots {
	p, ok := s.providers[providerID]
	if !ok {
		p = &providerSlots{}
		s.providers[providerID] = p
	}
	return p
}

// NoteProvider registra o slug do provedor para as métricas por provedor.
// Chamado pelo motor a cada resolução (em memória, sem I/O). Método do tipo
// concreto — não faz parte da porta: quem o chama faz a asserção de interface
// opcional slotProviderLabeller.
func (s *KeySlots) NoteProvider(providerID domain.ID, slug string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.providerLocked(providerID)
	if p.slug == slug {
		return
	}
	p.slug = slug
	s.emitProviderLocked(providerID)
}

// Acquire implementa domain.SlotLimiter.
func (s *KeySlots) Acquire(ctx context.Context, keyID, providerID domain.ID, waitCap time.Duration) (func(), time.Duration, error) {
	s.mu.Lock()
	k := s.keyLocked(keyID, providerID)
	if !k.held(s.now()) {
		// Vaga livre: registra e devolve a liberação imediatamente.
		k.inflight++
		s.emitProviderLocked(providerID)
		s.mu.Unlock()
		return s.releaser(keyID), 0, nil
	}
	if waitCap <= 0 {
		// Teto zero: não espera — estoura na hora com a recusa original.
		err := s.exhaustedLocked(k)
		s.mu.Unlock()
		return nil, 0, err
	}

	// Ocupada: entra na fila da chave (FIFO) e espera.
	w := newSlotWaiter()
	k.waiters = append(k.waiters, w)
	waiters, hold := len(k.waiters), k.hold
	s.emitProviderLocked(providerID)
	s.mu.Unlock()

	s.logf(slog.LevelDebug, "key saturated; request queued",
		"key_id", keyID, "waiters", waiters, "hold", hold.String())

	return s.wait(ctx, k, w, waitCap)
}

// wait é o laço de espera de um espera da fila de uma chave: vaga (acordo na
// fila), sondagem (um espera por hold), teto ou contexto. Sai com a vaga
// registrada (inflight++) ou com o espera fora da fila.
func (s *KeySlots) wait(ctx context.Context, k *keySlot, w *slotWaiter, waitCap time.Duration) (func(), time.Duration, error) {
	start := time.Now()
	capTimer := time.After(waitCap)

	for {
		// Sondagem: o temporizador de cada espera aponta para o próximo
		// instante em que UM espera pode passar (nextProbe); quem chega
		// atrasado ao portão (outro já passou neste ciclo) rearma para o
		// próximo. Sem hold (não deveria acontecer com a chave ocupada)
		// não há sondagem — só vaga, teto ou contexto.
		var probeTimer <-chan time.Time
		s.mu.Lock()
		if k.hold > 0 {
			d := k.nextProbe.Sub(s.now())
			if d < 0 {
				d = 0
			}
			probeTimer = time.After(d)
		}
		s.mu.Unlock()

		select {
		case <-w.ch:
			// Vaga (liberação na chave): o espera já saiu da fila.
			if err := ctx.Err(); err != nil {
				s.emitProvider(k.providerID)
				return nil, time.Since(start), err
			}
			s.mu.Lock()
			k.inflight++
			s.emitProviderLocked(k.providerID)
			s.mu.Unlock()
			return s.releaser(k.id), time.Since(start), nil

		case <-probeTimer:
			s.mu.Lock()
			if s.now().Before(k.nextProbe) {
				// Outro espera passou neste ciclo: espera o próximo portão.
				s.mu.Unlock()
				continue
			}
			// Este espera sonda agora (a chave segue ocupada até sinal
			// contrário — se o provedor recusar de novo, o chain a
			// reocupa e ele volta à fila); o próximo só daqui a hold.
			k.nextProbe = s.now().Add(k.hold)
			k.waiters = removeWaiter(k.waiters, w)
			k.inflight++
			s.emitProviderLocked(k.providerID)
			s.mu.Unlock()
			return s.releaser(k.id), time.Since(start), nil

		case <-capTimer:
			s.mu.Lock()
			k.waiters = removeWaiter(k.waiters, w)
			err := s.exhaustedLocked(k)
			s.emitProviderLocked(k.providerID)
			s.mu.Unlock()
			// O aviso é do chain, que decide o repasse; aqui só o rastro da espera.
			s.logf(slog.LevelDebug, "key wait cap exhausted",
				"key_id", k.id, "status_code", err.StatusCode, "waited", time.Since(start).String())
			return nil, time.Since(start), err

		case <-ctx.Done():
			s.mu.Lock()
			k.waiters = removeWaiter(k.waiters, w)
			s.emitProviderLocked(k.providerID)
			s.mu.Unlock()
			return nil, time.Since(start), ctx.Err()
		}
	}
}

// WaitAny implementa domain.SlotLimiter: espera uma vaga em qualquer chave do
// provedor (sessão nova com todas ocupadas). Acorda com uma liberação em
// qualquer chave do provedor que não tenha espera próprio, ou na re-resolução
// periódica (um espera do provedor por hold) — quem chama re-resolve e a
// escolha de novo decide para qual chave ir; nenhuma vaga fica reservada.
func (s *KeySlots) WaitAny(ctx context.Context, providerID domain.ID, waitCap time.Duration) error {
	s.mu.Lock()
	p := s.providerLocked(providerID)
	if waitCap <= 0 {
		err := s.exhaustedProviderLocked(p)
		s.mu.Unlock()
		return err
	}
	w := newSlotWaiter()
	p.any = append(p.any, w)
	s.emitProviderLocked(providerID)
	s.mu.Unlock()

	capTimer := time.After(waitCap)

	for {
		var recheckTimer <-chan time.Time
		s.mu.Lock()
		if p.recheck > 0 {
			d := p.nextRecheck.Sub(s.now())
			if d < 0 {
				d = 0
			}
			recheckTimer = time.After(d)
		}
		s.mu.Unlock()

		select {
		case <-w.ch:
			// Liberação em uma chave do provedor: o espera já saiu da fila.
			s.emitProvider(providerID)
			return nil

		case <-recheckTimer:
			s.mu.Lock()
			if s.now().Before(p.nextRecheck) {
				s.mu.Unlock()
				continue
			}
			// Este espera re-resolve agora; o próximo só daqui a hold — é a
			// sondagem da fila do provedor (chave ocupada por cliente externo
			// expira pelo tempo e nenhuma liberação nossa vai acordá-la).
			p.nextRecheck = s.now().Add(p.recheck)
			p.any = removeWaiter(p.any, w)
			s.emitProviderLocked(providerID)
			s.mu.Unlock()
			return nil

		case <-capTimer:
			s.mu.Lock()
			p.any = removeWaiter(p.any, w)
			err := s.exhaustedProviderLocked(p)
			s.emitProviderLocked(providerID)
			s.mu.Unlock()
			return err

		case <-ctx.Done():
			s.mu.Lock()
			p.any = removeWaiter(p.any, w)
			s.emitProviderLocked(providerID)
			s.mu.Unlock()
			return ctx.Err()
		}
	}
}

// MarkSaturated implementa domain.SlotLimiter.
func (s *KeySlots) MarkSaturated(keyID, providerID domain.ID, level int, statusCode int, body []byte, hold time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.keyLocked(keyID, providerID)
	now := s.now()
	// Borda: a chave ENTROU em ocupação agora (não estava ocupada em now —
	// inclusive ocupação com level 0 já expirada, encerrada na passagem).
	entered := !k.held(now) && hold > 0

	if hold > 0 {
		k.saturated = true
		k.level = max(level, 0)
		k.until = now.Add(hold)
		k.nextProbe = now.Add(hold)
	} else {
		// Sem hold não há ocupação (só fica o registro da recusa): equivale
		// ao resfriamento desligado da #66 — a não-penalização continua.
		k.saturated = false
		k.nextProbe = time.Time{}
	}
	k.since = now
	k.hold = hold
	k.refusalStatus = statusCode
	k.refusalBody = truncateRefusal(body)

	p := s.providerLocked(providerID)
	p.lastRefusalKey = keyID
	if hold > 0 {
		p.recheck = hold
		p.nextRecheck = now.Add(hold)
	}
	s.emitProviderLocked(providerID)
	return entered
}

// IsSaturated implementa domain.SlotLimiter.
func (s *KeySlots) IsSaturated(keyID domain.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok {
		return false
	}
	return k.held(s.now())
}

// Inflight implementa domain.SlotLimiter.
func (s *KeySlots) Inflight(keyID domain.ID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok {
		return 0
	}
	return k.inflight
}

// Waiters implementa domain.SlotLimiter.
func (s *KeySlots) Waiters(keyID domain.ID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok {
		return 0
	}
	return len(k.waiters)
}

// releaser devolve a função de liberação da vaga da chave — idempotente
// (chamar mais de uma vez é erro do caller, não da contagem).
func (s *KeySlots) releaser(keyID domain.ID) func() {
	var once sync.Once
	return func() {
		once.Do(func() { s.release(keyID) })
	}
}

// release decrementa o em-voo e propaga a vaga: encerra a ocupação quando
// cai abaixo do level (vaga real), acorda UM espera da fila da chave (FIFO)
// ou, sem espera na chave, UM da fila "qualquer chave" do provedor.
func (s *KeySlots) release(keyID domain.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok || k.inflight <= 0 {
		return
	}
	k.inflight--
	if k.saturated && k.inflight < k.level {
		k.saturated = false
	}
	if !wakeOne(&k.waiters) {
		p := s.providerLocked(k.providerID)
		wakeOne(&p.any)
	}
	s.emitProviderLocked(k.providerID)
}

// exhaustedLocked monta o erro do teto com a recusa ORIGINAL guardada da
// chave (mutex seguro).
func (s *KeySlots) exhaustedLocked(k *keySlot) *domain.WaitExhaustedError {
	return &domain.WaitExhaustedError{
		KeyID:      k.id,
		StatusCode: k.refusalStatus,
		Body:       append([]byte(nil), k.refusalBody...),
	}
}

// exhaustedProviderLocked monta o erro do teto da fila "qualquer chave" com a
// recusa mais recente do provedor (mutex seguro).
func (s *KeySlots) exhaustedProviderLocked(p *providerSlots) *domain.WaitExhaustedError {
	k, ok := s.keys[p.lastRefusalKey]
	if !ok {
		return &domain.WaitExhaustedError{}
	}
	return &domain.WaitExhaustedError{
		KeyID:      k.id,
		StatusCode: k.refusalStatus,
		Body:       append([]byte(nil), k.refusalBody...),
	}
}

// emitProvider fixa os gauges do provedor (atalho sem o mutex).
func (s *KeySlots) emitProvider(providerID domain.ID) {
	s.mu.Lock()
	s.emitProviderLocked(providerID)
	s.mu.Unlock()
}

// emitProviderLocked fixa os gauges por provedor (soma das chaves + fila
// "qualquer chave"). Sem slug conhecido, não emite — o painel junta por slug
// e "unknown" nunca nasce de falta de NoteProvider. Mutex seguro.
func (s *KeySlots) emitProviderLocked(providerID domain.ID) {
	p := s.providers[providerID]
	if p == nil || p.slug == "" {
		return
	}
	inflight, waiters := 0, len(p.any)
	for _, k := range s.keys {
		if k.providerID == providerID {
			inflight += k.inflight
			waiters += len(k.waiters)
		}
	}
	observability.SetKeyInflight(p.slug, inflight)
	observability.SetKeyWaiters(p.slug, waiters)
}

// logf registra com o logger injetado (nil = nada; nunca slog.Default()).
func (s *KeySlots) logf(level slog.Level, msg string, args ...any) {
	if s.logger == nil {
		return
	}
	s.logger.Log(context.Background(), level, msg, args...)
}

// saturatedCount é quantas chaves estão ocupadas agora (leitura de teste).
func (s *KeySlots) saturatedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	n := 0
	for _, k := range s.keys {
		if k.held(now) {
			n++
		}
	}
	return n
}

// wakeOne acorda o primeiro da fila (FIFO), removendo-o. Devolve false com a
// fila vazia. Mutex seguro.
func wakeOne(queue *[]*slotWaiter) bool {
	q := *queue
	if len(q) == 0 {
		return false
	}
	w := q[0]
	*queue = q[1:]
	w.wake()
	return true
}

// removeWaiter tira w da fila (se presente).
func removeWaiter(queue []*slotWaiter, w *slotWaiter) []*slotWaiter {
	for i, x := range queue {
		if x == w {
			return append(queue[:i], queue[i+1:]...)
		}
	}
	return queue
}

// truncateRefusal copia até refusalBodyMaxBytes do corpo da recusa (o mesmo
// teto do detector e de readErrorBody — é o que o chain carrega de um erro).
func truncateRefusal(body []byte) []byte {
	if len(body) > refusalBodyMaxBytes {
		body = body[:refusalBodyMaxBytes]
	}
	return append([]byte(nil), body...)
}

// slotProviderLabeller é a interface opcional pela qual o motor ensina ao
// KeySlots o slug do provedor (métricas por provedor). Não faz parte da
// porta SlotLimiter.
type slotProviderLabeller interface {
	NoteProvider(providerID domain.ID, slug string)
}
