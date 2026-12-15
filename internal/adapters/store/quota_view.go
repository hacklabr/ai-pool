package store

import (
	"sync"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// MemoryQuotaView implementa domain.QuotaView em memória: a última leitura de
// cota de cada chave (RF-14). Get é O(1) e sem I/O — pode ser consultada no
// caminho de escolha de chave. Também implementa domain.QuotaOutcomeView para
// lembrar o desfecho das tentativas que não produzem fotografia, como no_plan.
//
// Put só substitui uma fotografia por outra não mais antiga (ReadAt maior ou
// igual): leitores concorrentes (painel sob demanda, leitura periódica) nunca
// fazem a view voltar no tempo. PutOutcome segue a mesma regra pelo instante
// At. As fotografias são tratadas como imutáveis — ninguém muta as janelas de
// uma fotografia já guardada.
type MemoryQuotaView struct {
	mu       sync.RWMutex
	byKey    map[domain.ID]domain.QuotaSnapshot
	outcomes map[domain.ID]domain.QuotaOutcome
}

// Compile-time: o adapter satisfaz as portas do domínio.
var _ domain.QuotaView = (*MemoryQuotaView)(nil)
var _ domain.QuotaOutcomeView = (*MemoryQuotaView)(nil)

// NewMemoryQuotaView cria a view vazia.
func NewMemoryQuotaView() *MemoryQuotaView {
	return &MemoryQuotaView{
		byKey:    make(map[domain.ID]domain.QuotaSnapshot),
		outcomes: make(map[domain.ID]domain.QuotaOutcome),
	}
}

// Get devolve a última fotografia da chave (ok=false se nunca lida).
func (v *MemoryQuotaView) Get(keyID domain.ID) (domain.QuotaSnapshot, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	snap, ok := v.byKey[keyID]
	return snap, ok
}

// Put guarda a fotografia da chave, a menos que já exista uma mais recente.
func (v *MemoryQuotaView) Put(snap domain.QuotaSnapshot) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if cur, ok := v.byKey[snap.KeyID]; ok && snap.ReadAt.Before(cur.ReadAt) {
		return
	}
	v.byKey[snap.KeyID] = snap
}

// PutOutcome guarda o desfecho da tentativa, a menos que já exista um mais
// recente. Diferentemente de Put, também registra leituras malsucedidas.
func (v *MemoryQuotaView) PutOutcome(keyID domain.ID, outcome domain.QuotaOutcome) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if cur, ok := v.outcomes[keyID]; ok && outcome.At.Before(cur.At) {
		return
	}
	v.outcomes[keyID] = outcome
}

// LastOutcome devolve o desfecho da última tentativa da chave (ok=false se
// nenhuma leitura no provedor terminou desde a criação da view).
func (v *MemoryQuotaView) LastOutcome(keyID domain.ID) (domain.QuotaOutcome, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	outcome, ok := v.outcomes[keyID]
	return outcome, ok
}
