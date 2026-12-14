package store

import (
	"sync"

	"github.com/hacklabr/ai-pool/internal/domain"
)

// MemoryQuotaView implementa domain.QuotaView em memória: a última leitura de
// cota de cada chave (RF-14). Get é O(1) e sem I/O — pode ser consultada no
// caminho de escolha de chave.
//
// Put só substitui uma fotografia por outra não mais antiga (ReadAt maior ou
// igual): leitores concorrentes (painel sob demanda, leitura periódica) nunca
// fazem a view voltar no tempo. As fotografias são tratadas como imutáveis —
// ninguém muta as janelas de uma fotografia já guardada.
type MemoryQuotaView struct {
	mu    sync.RWMutex
	byKey map[domain.ID]domain.QuotaSnapshot
}

// Compile-time: o adapter satisfaz a porta do domínio.
var _ domain.QuotaView = (*MemoryQuotaView)(nil)

// NewMemoryQuotaView cria a view vazia.
func NewMemoryQuotaView() *MemoryQuotaView {
	return &MemoryQuotaView{byKey: make(map[domain.ID]domain.QuotaSnapshot)}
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
