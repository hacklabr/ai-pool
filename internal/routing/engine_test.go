package routing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/hacklabr/ai-pool/internal/adapters/store"
	"github.com/hacklabr/ai-pool/internal/domain"
)

// =============================================================================
// Testes do RoutingEngine — escolha de chave para sessão nova pela folga real
// do plano (RF-16) e o que NÃO pode mudar: afinidade, LRU como plano B e a
// lista de excluídas do failover.
//
// Estratégia: EngineDeps falso com contadores (prova que a escolha não adiciona
// I/O), LRU e afinidade REAIS em memória (Store do projeto — o ranking é
// determinístico quando se marca uma chave como usada antes da resolução) e a
// MemoryQuotaView real. O relógio do engine é fixo: a frescor da leitura é
// medida por ele.
// =============================================================================

const (
	engineTestOrgID      = domain.OrganizationID(1)
	engineTestProviderID = domain.ID(7)
	engineTestModel      = "test-model"
	engineTestUser       = domain.ID(42)
	engineTestMaxAge     = 15 * time.Minute
	// convKey é uma chave de conversa vinda de header (prefixo "id:").
	convKey = "id:conv-1"
)

// engineTestDeps implementa EngineDeps com um provider fixo e uma lista fixa
// de chaves, contando cada chamada.
type engineTestDeps struct {
	provider        domain.Provider
	keys            []domain.ProviderKey
	providerCalls   int
	listCalls       int
	reactivateCalls int
}

func (d *engineTestDeps) GetActiveProviderForModel(_ context.Context, _ domain.OrganizationID, model string) (*domain.Provider, error) {
	d.providerCalls++
	if model != engineTestModel {
		return nil, domain.ErrModelNotFound
	}
	p := d.provider
	return &p, nil
}

func (d *engineTestDeps) ListUsableByProvider(_ context.Context, _ domain.OrganizationID, providerID domain.ID) ([]domain.ProviderKey, error) {
	d.listCalls++
	out := make([]domain.ProviderKey, 0, len(d.keys))
	for _, k := range d.keys {
		if k.ProviderID == providerID {
			out = append(out, k)
		}
	}
	return out, nil
}

func (d *engineTestDeps) ReactivateExpiredKeys(_ context.Context, _ domain.OrganizationID, _ time.Time) ([]domain.ID, error) {
	d.reactivateCalls++
	return nil, nil
}

// engineTestDecryptor devolve o valor "cifrado" como plaintext e falha para
// os IDs configurados (simula chave que não decifra).
type engineTestDecryptor struct {
	failFor map[domain.ID]error
}

func (d engineTestDecryptor) Decrypt(_ context.Context, key domain.ProviderKey) ([]byte, error) {
	if err, fail := d.failFor[key.ID]; fail {
		return nil, err
	}
	return append([]byte(nil), key.EncryptedValue...), nil
}

// recordingLRU envolve o LRU real e registra o exclude de cada PickLeastUsed e
// as chamadas de MarkUsed — permite afirmar com precisão o que o motor pediu.
type recordingLRU struct {
	domain.LRUStore
	picks    [][]domain.ID
	markUsed []domain.ID
	disabled []domain.ID
}

func (r *recordingLRU) PickLeastUsed(ctx context.Context, providerID domain.ID, exclude []domain.ID) (*domain.KeyCandidate, error) {
	r.picks = append(r.picks, append([]domain.ID(nil), exclude...))
	return r.LRUStore.PickLeastUsed(ctx, providerID, exclude)
}

func (r *recordingLRU) MarkUsed(ctx context.Context, keyID domain.ID) error {
	r.markUsed = append(r.markUsed, keyID)
	return r.LRUStore.MarkUsed(ctx, keyID)
}

func (r *recordingLRU) OnKeyDisabled(ctx context.Context, keyID domain.ID) error {
	r.disabled = append(r.disabled, keyID)
	return r.LRUStore.OnKeyDisabled(ctx, keyID)
}

// countingView envolve a view real e conta as leituras (Get) — a escolha só
// pode consultar o mapa em memória.
type countingView struct {
	domain.QuotaView
	gets int
	puts int
}

func (v *countingView) Get(keyID domain.ID) (domain.QuotaSnapshot, bool) {
	v.gets++
	return v.QuotaView.Get(keyID)
}

func (v *countingView) Put(snap domain.QuotaSnapshot) {
	v.puts++
	v.QuotaView.Put(snap)
}

// engineFixture monta o motor com LRU/afinidade reais, view real e relógio
// fixo. As chaves entram na ordem dada (é a ordem do fallback final).
type engineFixture struct {
	deps     *engineTestDeps
	mem      *store.MemoryLRUStore
	lru      *recordingLRU
	affinity domain.AffinityStore
	view     *countingView
	decrypt  engineTestDecryptor
	engine   *RoutingEngine
	now      time.Time
	// cooldown é o resfriamento de concorrência aplicado pelo build (#66).
	cooldown time.Duration
}

func newEngineFixture(t *testing.T, keyIDs ...domain.ID) *engineFixture {
	t.Helper()
	f := &engineFixture{
		deps: &engineTestDeps{
			provider: domain.Provider{ID: engineTestProviderID, Slug: "test", BaseURL: "http://unused", APISpec: "openai"},
		},
		now:      time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		decrypt:  engineTestDecryptor{failFor: map[domain.ID]error{}},
		affinity: store.NewAffinityStore(),
	}
	for _, id := range keyIDs {
		f.deps.keys = append(f.deps.keys, domain.ProviderKey{
			ID: id, ProviderID: engineTestProviderID, OrgID: engineTestOrgID,
			Status: domain.KeyStatusEnabled, EncryptedValue: []byte(fmt.Sprintf("secret-%d", id)),
		})
	}
	f.mem = store.NewLRUStore()
	f.mem.SetCandidates(engineTestProviderID, keyIDs)
	f.lru = &recordingLRU{LRUStore: f.mem}
	f.view = &countingView{QuotaView: store.NewMemoryQuotaView()}
	f.engine = f.build(f.lru)
	return f
}

// build cria o motor com o LRU dado (nil para exercitar só o fallback final)
// e o resfriamento de concorrência configurado em f.cooldown (0 = desligado).
func (f *engineFixture) build(lru domain.LRUStore) *RoutingEngine {
	return NewRoutingEngine(f.deps, f.decrypt, lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(f.cooldown),
	)
}

// enableCooldown liga o resfriamento de concorrência (#66) com a duração dada
// e reconstrói o motor (mesmos deps, LRU, afinidade e relógio). Chamar ANTES
// de enable/put — SetQuotaView vale para o motor corrente.
func (f *engineFixture) enableCooldown(d time.Duration) {
	f.cooldown = d
	f.engine = f.build(f.lru)
}

// enable liga a escolha pela folga com o corte dado (0 = default de 100).
func (f *engineFixture) enable(skipPct float64) {
	if skipPct == 0 {
		skipPct = 100
	}
	f.engine.SetQuotaView(f.view, skipPct, engineTestMaxAge)
}

// put guarda uma leitura FRESCA (lida agora, no relógio do engine) com as
// janelas nos percentuais usados dados.
func (f *engineFixture) put(keyID domain.ID, usedPct ...float64) {
	f.putReadAt(keyID, f.now, usedPct...)
}

func (f *engineFixture) putReadAt(keyID domain.ID, readAt time.Time, usedPct ...float64) {
	snap := domain.QuotaSnapshot{KeyID: keyID, ProviderID: engineTestProviderID, Source: "test", ReadAt: readAt}
	for i, u := range usedPct {
		v := u
		kinds := []domain.QuotaWindowKind{domain.QuotaWindow5h, domain.QuotaWindowWeekly, domain.QuotaWindowMonthly}
		snap.Windows = append(snap.Windows, domain.QuotaWindow{Kind: kinds[i%3], UsedPct: &v})
	}
	f.view.Put(snap)
}

// used marca a chave como usada no LRU real AGORA — as demais (nunca usadas)
// passam à frente no ranking, e as marcadas ficam ordenadas entre si pela
// ordem das chamadas. É o que torna "o LRU de hoje" determinístico no teste.
func (f *engineFixture) used(keyIDs ...domain.ID) {
	for _, id := range keyIDs {
		if err := f.mem.MarkUsed(context.Background(), id); err != nil {
			panic(err)
		}
	}
}

// resolveNewSession resolve uma SESSÃO NOVA (sem chave de conversa).
func (f *engineFixture) resolveNewSession(t *testing.T, exclude ...domain.ID) *domain.KeyResolution {
	t.Helper()
	res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, "", exclude)
	if err != nil {
		t.Fatalf("ResolveKeyWithAffinity: %v", err)
	}
	if res == nil {
		t.Fatal("ResolveKeyWithAffinity: resolução nil sem erro")
	}
	return res
}

func mustResolveKey(t *testing.T, res *domain.KeyResolution, want domain.ID, why string) {
	t.Helper()
	if res.Key.ID != want {
		t.Errorf("%s: key_id = %d, want %d", why, res.Key.ID, want)
	}
}

func excludeHas(list []domain.ID, id domain.ID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

// --- Afinidade intacta -------------------------------------------------------

// Sessão existente fica na chave lembrada mesmo com outra chave muito mais
// folgada — e mesmo quando a própria chave lê 100% de uso.
func TestEngine_AffinityWinsOverQuota(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 100)
	f.put(2, 0)
	f.enable(100)
	f.used(1) // a LRU também preferiria a 2 — só a afinidade explica a escolha
	if err := f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	for i := 0; i < 3; i++ {
		res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
			engineTestModel, convKey, nil)
		if err != nil {
			t.Fatalf("ResolveKeyWithAffinity: %v", err)
		}
		mustResolveKey(t, res, 1, "sessão existente deve manter a chave")
		if !res.ViaAffinity {
			t.Error("ViaAffinity = false, want true")
		}
	}
	if len(f.lru.picks) != 0 {
		t.Errorf("afinidade não deveria consultar o LRU; picks = %v", f.lru.picks)
	}
}

// A chave de afinidade excluída (já tentada neste request) continua caindo
// para a escolha de sessão nova — comportamento anterior preservado.
func TestEngine_AffinityExcludedFallsToQuota(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 0)
	f.put(2, 0)
	f.enable(100)
	f.used(2)
	_ = f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3)

	res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, convKey, []domain.ID{1})
	if err != nil {
		t.Fatalf("ResolveKeyWithAffinity: %v", err)
	}
	mustResolveKey(t, res, 2, "afinidade excluída → escolha de sessão nova entre as demais")
	if res.ViaAffinity {
		t.Error("ViaAffinity = true, want false")
	}
}

// --- Escolha pela folga ------------------------------------------------------

// Sessão nova com duas chaves em 80% e 20% de uso → vai para a de 20%.
func TestEngine_NewSessionPicksMostHeadroom(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 80)
	f.put(2, 20)
	f.enable(100)
	f.used(2) // a LRU pura escolheria a 1

	res := f.resolveNewSession(t)
	mustResolveKey(t, res, 2, "deve escolher a chave com mais folga")
	if res.ViaAffinity {
		t.Error("ViaAffinity = true em sessão nova, want false")
	}
	if res.DecryptedValue == nil || string(res.DecryptedValue) != "secret-2" {
		t.Errorf("DecryptedValue = %q, want o valor da chave 2", res.DecryptedValue)
	}
	// A escolha marca a chave como usada no LRU (como a afinidade faz) e não
	// passa por PickLeastUsed quando não há empate.
	if len(f.lru.markUsed) != 1 || f.lru.markUsed[0] != 2 {
		t.Errorf("MarkUsed = %v, want [2]", f.lru.markUsed)
	}
	if len(f.lru.picks) != 0 {
		t.Errorf("sem empate não deveria consultar o LRU; picks = %v", f.lru.picks)
	}
}

// A chave que lê 100% nunca é escolhida para sessão nova enquanto houver outra
// utilizável — em várias resoluções seguidas (a LRU pura alternaria).
func TestEngine_FullKeyNeverChosenAcrossResolutions(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 100)
	f.put(2, 10)
	f.enable(100)

	for i := 0; i < 6; i++ {
		res := f.resolveNewSession(t)
		mustResolveKey(t, res, 2, "chave cheia não pode ser escolhida para sessão nova")
	}
}

// Duas janelas na mesma chave: a MAIS CHEIA é a que manda (MaxUsedPct).
func TestEngine_FullestWindowDecides(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 10, 100, 30) // 5h em 10%, semanal em 100%, mensal em 30% → cheia
	f.put(2, 95)
	f.enable(100)
	f.used(2)

	mustResolveKey(t, f.resolveNewSession(t), 2, "qualquer janela em 100% exclui a chave")
}

// Todas as candidatas em percentual >= corte → o filtro é ignorado e vale o
// LRU de hoje (a primeira da fila é escolhida mesmo estando cheia).
func TestEngine_AllFullIgnoresFilter(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 100)
	f.put(2, 100)
	f.enable(100)
	f.used(2) // LRU: 1 primeiro

	mustResolveKey(t, f.resolveNewSession(t), 1, "filtro ignorado quando todas estão cheias")

	// Corte menor (90): 95% e 100% também contam como cheias → ignorado.
	g := newEngineFixture(t, 1, 2)
	g.put(1, 95)
	g.put(2, 100)
	g.enable(90)
	g.used(2)
	mustResolveKey(t, g.resolveNewSession(t), 1, "filtro ignorado com corte em 90")
}

// Sem leitura, com leitura velha ou sem percentual → a ordem é a do LRU de hoje.
func TestEngine_NoFreshSnapshotFallsToLRU(t *testing.T) {
	cases := []struct {
		name string
		put  func(f *engineFixture)
	}{
		{"sem leitura", func(f *engineFixture) {}},
		{"leitura velha (além do maxAge)", func(f *engineFixture) {
			f.putReadAt(1, f.now.Add(-engineTestMaxAge-time.Second), 100)
			f.putReadAt(2, f.now.Add(-engineTestMaxAge-time.Second), 0)
		}},
		{"leitura sem ReadAt", func(f *engineFixture) {
			f.putReadAt(1, time.Time{}, 100)
			f.putReadAt(2, time.Time{}, 0)
		}},
		{"leitura sem percentual", func(f *engineFixture) {
			f.put(1) // fresca, mas nenhuma janela informa percentual
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t, 1, 2)
			tc.put(f)
			f.enable(100)
			f.used(2) // LRU: 1 primeiro
			mustResolveKey(t, f.resolveNewSession(t), 1, "deve seguir o LRU de hoje")
			if len(f.lru.picks) != 1 {
				t.Errorf("deveria ter passado por PickLeastUsed uma vez; picks = %v", f.lru.picks)
			}
		})
	}
}

// Leitura velha não filtra; leitura EXATAMENTE na idade máxima ainda é fresca.
func TestEngine_FreshnessBoundary(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.putReadAt(1, f.now.Add(-engineTestMaxAge), 100) // fresca por igualdade
	f.putReadAt(2, f.now.Add(-engineTestMaxAge), 0)
	f.enable(100)
	f.used(2)
	mustResolveKey(t, f.resolveNewSession(t), 2, "leitura na idade exata ainda vale")
}

// Empate na folga → ganha a menos usada recentemente ENTRE as empatadas; a
// chave menos usada de todas, mas com folga menor, fica de fora.
func TestEngine_TieBrokenByLRUAmongTied(t *testing.T) {
	f := newEngineFixture(t, 1, 2, 3)
	f.put(1, 50) // empatada
	f.put(2, 50) // empatada
	f.put(3, 90) // aberta, mas com menos folga
	f.enable(100)
	f.used(2) // a 3 (nunca usada) seria a primeira da LRU pura; entre as
	// empatadas, só a 2 foi usada — a 1 é a menos usada recentemente

	res := f.resolveNewSession(t)
	mustResolveKey(t, res, 1, "empate → menos usada recentemente entre as empatadas")

	if len(f.lru.picks) != 1 {
		t.Fatalf("PickLeastUsed calls = %d, want 1", len(f.lru.picks))
	}
	got := f.lru.picks[0]
	if !excludeHas(got, 3) {
		t.Errorf("exclude do desempate deveria conter a chave 3 (não empatada); got %v", got)
	}
	if excludeHas(got, 1) || excludeHas(got, 2) {
		t.Errorf("exclude do desempate não deveria conter as empatadas; got %v", got)
	}
}

// Diferença de até 0,01 ponto percentual conta como empate; acima disso, não.
func TestEngine_TieEpsilon(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 50)    // folga 50
	f.put(2, 50.01) // folga 49,99 → empate
	f.enable(100)
	f.used(2) // menos usada entre as empatadas: 1
	mustResolveKey(t, f.resolveNewSession(t), 1, "diferença de 0,01 é empate")

	g := newEngineFixture(t, 1, 2)
	g.put(1, 50)
	g.put(2, 50.02) // folga 49,98 → não é empate
	g.enable(100)
	g.used(1) // a 2 é a menos usada — mas a folga decide
	mustResolveKey(t, g.resolveNewSession(t), 1, "diferença acima de 0,01 decide pela folga")
	if len(g.lru.picks) != 0 {
		t.Errorf("sem empate não deveria consultar o LRU; picks = %v", g.lru.picks)
	}
}

// A lista de excluídas do failover continua valendo junto com o filtro.
func TestEngine_ExcludeHonoredWithQuotaFilter(t *testing.T) {
	f := newEngineFixture(t, 1, 2, 3)
	f.put(1, 10) // a de mais folga
	f.put(2, 50)
	f.put(3, 50)
	f.enable(100)
	f.used(3) // entre 2 e 3 (empatadas), a 2 é a menos usada

	res := f.resolveNewSession(t, 1)
	mustResolveKey(t, res, 2, "chave excluída (já tentada) não pode voltar")

	res = f.resolveNewSession(t, 1, 2)
	mustResolveKey(t, res, 3, "segunda excluída → resta a terceira")

	if got := f.lru.picks[0]; !excludeHas(got, 1) {
		t.Errorf("exclude do desempate deveria carregar as excluídas do failover; got %v", got)
	}

	// Todas excluídas → esgotou, como hoje.
	if _, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, "", []domain.ID{1, 2, 3}); !errors.Is(err, domain.ErrNoKeysAvailable) {
		t.Errorf("err = %v, want ErrNoKeysAvailable", err)
	}
}

// Com algumas cheias e outra aberta, o filtro segue valendo — a LRU pura
// escolheria uma das cheias (nunca usadas).
func TestEngine_SomeFullKeysKeepsFilter(t *testing.T) {
	f := newEngineFixture(t, 1, 2, 3)
	f.put(1, 0)
	f.put(2, 100)
	f.put(3, 100)
	f.enable(100)
	f.used(1) // a LRU pura escolheria a 2 ou a 3 (zero) — ambas cheias
	mustResolveKey(t, f.resolveNewSession(t), 1, "entre as candidatas restantes só a 1 está aberta")
}

// Sessão nova com uma chave cheia e outra SEM leitura: sem folga conhecida,
// cai no LRU — mas o LRU recebe a cheia na lista de exclusão.
func TestEngine_LRUFallbackExcludesFullKeys(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 100) // cheia, e a primeira da fila LRU (nunca usada)
	f.enable(100)
	f.used(2)

	mustResolveKey(t, f.resolveNewSession(t), 2, "LRU de fallback não pode devolver a cheia")
	if len(f.lru.picks) != 1 || !excludeHas(f.lru.picks[0], 1) {
		t.Errorf("PickLeastUsed deveria excluir a cheia; picks = %v", f.lru.picks)
	}
	if len(f.lru.disabled) != 0 {
		t.Errorf("OnKeyDisabled não deveria ser chamado; disabled = %v", f.lru.disabled)
	}
}

// Sem LRU (nil), o fallback final "primeira utilizável não excluída" pula as
// cheias — e, quando só sobra a cheia, o filtro é ignorado (nunca recusa).
func TestEngine_FinalFallbackExcludesFullKeys(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 100)
	f.engine = f.build(nil)
	f.enable(100)

	mustResolveKey(t, f.resolveNewSession(t), 2, "fallback final não pode devolver a cheia")

	// Só a cheia sobra (a outra excluída) → filtro ignorado: a cheia atende.
	mustResolveKey(t, f.resolveNewSession(t, 2), 1, "sozinha, a cheia atende (nunca recusa)")

	// Todas excluídas → esgotou, como hoje.
	if _, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, "", []domain.ID{1, 2}); !errors.Is(err, domain.ErrNoKeysAvailable) {
		t.Errorf("err = %v, want ErrNoKeysAvailable", err)
	}
}

// Falha ao descriptografar a escolha pela folga: erro explícito, como no LRU
// de hoje (nunca um erro "por causa da cota", e nunca a chave errada).
func TestEngine_QuotaPickDecryptFailure(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.put(1, 80)
	f.put(2, 20)
	f.enable(100)
	f.decrypt.failFor[2] = errors.New("kek indisponível")

	_, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, "", nil)
	if err == nil || !strings.Contains(err.Error(), "quota decrypt") {
		t.Errorf("err = %v, want erro de decrypt da escolha pela folga", err)
	}
}

// --- Interruptor desligado ---------------------------------------------------

// Sem SetQuotaView (ou com view nil), o comportamento é o de antes mesmo com
// leituras na view — e a view nunca é consultada.
func TestEngine_DisabledKeepsTodayBehaviour(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *engineFixture)
	}{
		{"SetQuotaView nunca chamado", func(f *engineFixture) {}},
		{"SetQuotaView(nil)", func(f *engineFixture) { f.engine.SetQuotaView(nil, 100, engineTestMaxAge) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t, 1, 2)
			f.put(1, 80)
			f.put(2, 20)
			tc.setup(f)
			// LRU puro: 1 (nunca usada) e depois 2 — a leitura (1 em 80%, 2 em
			// 20%) não influencia.
			f.used(2)
			mustResolveKey(t, f.resolveNewSession(t), 1, "desligado → LRU de hoje")
			mustResolveKey(t, f.resolveNewSession(t), 2, "desligado → LRU de hoje (segunda resolução)")
			if f.view.gets != 0 {
				t.Errorf("view consultada %d vezes com o recurso desligado, want 0", f.view.gets)
			}
		})
	}
}

// --- Zero I/O ----------------------------------------------------------------

// A escolha não adiciona I/O: o número de chamadas ao repositório por resolução
// é o mesmo com e sem a view; a view só recebe Get (nunca Put).
func TestEngine_SelectionAddsNoIO(t *testing.T) {
	const resolutions = 4

	plain := newEngineFixture(t, 1, 2)
	for i := 0; i < resolutions; i++ {
		plain.resolveNewSession(t)
	}

	f := newEngineFixture(t, 1, 2)
	f.put(1, 80)
	f.put(2, 20)
	f.enable(100)
	putsAfterSetup := f.view.puts
	for i := 0; i < resolutions; i++ {
		f.resolveNewSession(t)
	}

	if f.deps.listCalls != plain.deps.listCalls {
		t.Errorf("ListUsableByProvider = %d, want %d (igual ao motor sem a view)", f.deps.listCalls, plain.deps.listCalls)
	}
	if f.deps.listCalls != resolutions {
		t.Errorf("ListUsableByProvider = %d, want %d", f.deps.listCalls, resolutions)
	}
	if f.deps.providerCalls != plain.deps.providerCalls || f.deps.reactivateCalls != plain.deps.reactivateCalls {
		t.Errorf("chamadas ao repositório divergem do motor sem a view: provider %d/%d, reactivate %d/%d",
			f.deps.providerCalls, plain.deps.providerCalls, f.deps.reactivateCalls, plain.deps.reactivateCalls)
	}
	if want := resolutions * 2; f.view.gets != want {
		t.Errorf("view.Get = %d, want %d (uma consulta em memória por candidata)", f.view.gets, want)
	}
	if f.view.puts != putsAfterSetup {
		t.Errorf("view.Put = %d, want %d (a escolha nunca escreve na view)", f.view.puts, putsAfterSetup)
	}
}

// --- Log ---------------------------------------------------------------------

// A escolha pela folga emite uma linha de debug com key_id e a folga usada —
// e nada além de IDs e números.
func TestEngine_QuotaSelectionLogsKeyAndHeadroom(t *testing.T) {
	var buf bytes.Buffer
	f := newEngineFixture(t, 1, 2)
	f.put(1, 80)
	f.put(2, 20.01) // folga 79,99
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil,
		slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		WithEngineClock(func() time.Time { return f.now }))
	f.enable(100)

	f.resolveNewSession(t)

	out := buf.String()
	if !strings.Contains(out, "quota-aware key selection") {
		t.Fatalf("linha de debug ausente:\n%s", out)
	}
	if !strings.Contains(out, "key_id=2") || !strings.Contains(out, "headroom_pct=79.99") {
		t.Errorf("linha sem key_id/folga esperados:\n%s", out)
	}
	if strings.Contains(out, "secret-") {
		t.Errorf("log vazou segredo:\n%s", out)
	}
	if !strings.Contains(out, "reason=quota") {
		t.Errorf("CONTEXT CACHE MISS deveria levar reason=quota:\n%s", out)
	}
}

// =============================================================================
// Resfriamento por recusa de concorrência (issue #66, RF-20).
//
// Chave recusada pelo provedor por limite de requisições simultâneas fica
// fora da escolha de SESSÃO NOVA (folga, LRU e fallback final — mesma
// mecânica das cheias) até o resfriamento expirar; a afinidade não olha o
// resfriamento; com todas em resfriamento, o filtro é ignorado.
// =============================================================================

// refuseKey registra no motor uma recusa de concorrência da chave (#66).
func (f *engineFixture) refuseKey(t *testing.T, keyID domain.ID, statusCode int, body string) {
	t.Helper()
	if err := f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, keyID,
		engineTestProviderID, "kimi", statusCode, []byte(body)); err != nil {
		t.Fatalf("OnKeyConcurrencyRefusal(key %d): %v", keyID, err)
	}
}

// cooldownEntries devolve quantas chaves estão ocupadas no KeySlots do motor
// (o resfriamento da #66 agora é a ocupação do KeySlots — sem Acquire, o
// em-voo é 0 e ela vale pelo hold e expira pelo relógio).
func (f *engineFixture) cooldownEntries() int {
	slots, ok := f.engine.slots.(*KeySlots)
	if !ok {
		panic("engine sem KeySlots concreto")
	}
	return slots.saturatedCount()
}

// concurrencyRefusalsCount lê aipp_key_concurrency_refusals_total{provider}
// do registry global (o DefaultRegisterer do promauto) — os testes do pacote
// rodam no mesmo processo, por isso a label única e a comparação por delta.
func concurrencyRefusalsCount(t *testing.T, provider string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "aipp_key_concurrency_refusals_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "provider" && lp.GetValue() == provider {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// Depois de uma recusa a chave fica fora da sessão nova — fora do LRU
// (excluída da consulta) mesmo sendo a menos usada recentemente; dentro do
// resfriamento continua fora; expirado, volta a ser candidata normalmente.
func TestEngine_CooldownSkipsKeyForNewSession(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.used(2) // a LRU pura escolheria a 1
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	mustResolveKey(t, f.resolveNewSession(t), 2, "chave em resfriamento fica fora da sessão nova")
	if len(f.lru.picks) != 1 || !excludeHas(f.lru.picks[0], 1) {
		t.Errorf("PickLeastUsed deveria excluir a chave em resfriamento; picks = %v", f.lru.picks)
	}

	// Ainda dentro do resfriamento: segue fora (LRU agora também preferiria
	// a 1 — só o resfriamento explica a escolha).
	f.now = f.now.Add(4 * time.Second)
	mustResolveKey(t, f.resolveNewSession(t), 2, "dentro do resfriamento continua fora")

	// Expirado (now < until deixa de valer): volta.
	f.now = f.now.Add(2 * time.Second)
	mustResolveKey(t, f.resolveNewSession(t), 1, "expirado o resfriamento, a chave volta")
	if f.cooldownEntries() != 0 {
		t.Errorf("resfriamento expirado deveria ser descartado na passagem; entradas = %d", f.cooldownEntries())
	}
}

// O resfriamento entra como "cheia" no ranking: a chave fica fora da escolha
// pela folga mesmo tendo a maior folga — com ou sem leitura de cota.
func TestEngine_CooldownBeatsHeadroom(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.put(1, 0) // a de mais folga — mas recusada por concorrência
	f.put(2, 90)
	f.enable(100)
	f.refuseKey(t, 1, 429, kimiConcurrencyBody)

	mustResolveKey(t, f.resolveNewSession(t), 2, "chave em resfriamento não concorre pela folga")

	// Exatamente no fim do resfriamento já volta (now < until).
	f.now = f.now.Add(5 * time.Second)
	mustResolveKey(t, f.resolveNewSession(t), 1, "expirado, a folga decide de novo")
}

// Com o fallback final (sem LRU), a chave em resfriamento também é pulada —
// mesma mecânica das cheias.
func TestEngine_FinalFallbackSkipsCooldown(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.cooldown = 5 * time.Second
	f.engine = f.build(nil) // sem LRU: só o fallback final
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	mustResolveKey(t, f.resolveNewSession(t), 2, "fallback final não pode devolver a em resfriamento")
	// Só a em resfriamento sobra (a outra excluída) → filtro ignorado: atende.
	mustResolveKey(t, f.resolveNewSession(t, 2), 1, "sozinha, a em resfriamento atende (nunca recusa)")
}

// Afinidade ignora o resfriamento (ADR-0020: afinidade vence; se a chave
// recusar de novo, o chain trata) — sessão existente segue na chave lembrada.
func TestEngine_AffinityIgnoresCooldown(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.put(1, 0)
	f.put(2, 0)
	f.enable(100)
	_ = f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3)
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	for i := 0; i < 3; i++ {
		res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
			engineTestModel, convKey, nil)
		if err != nil {
			t.Fatalf("ResolveKeyWithAffinity: %v", err)
		}
		mustResolveKey(t, res, 1, "afinidade não olha o resfriamento")
		if !res.ViaAffinity {
			t.Error("ViaAffinity = false, want true")
		}
	}
	if len(f.lru.picks) != 0 {
		t.Errorf("afinidade não deveria consultar o LRU; picks = %v", f.lru.picks)
	}
}

// A chave de afinidade excluída (já tentada) cai para a sessão nova — e aí o
// resfriamento a tira da escolha, como qualquer outra.
func TestEngine_AffinityExcludedFallsToNewSessionWithoutCoolingKey(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.used(2)
	_ = f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3)
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, convKey, []domain.ID{1})
	if err != nil {
		t.Fatalf("ResolveKeyWithAffinity: %v", err)
	}
	mustResolveKey(t, res, 2, "afinidade excluída → sessão nova sem a em resfriamento")
	if res.ViaAffinity {
		t.Error("ViaAffinity = true, want false")
	}
}

// Todas as candidatas em resfriamento → filtro ignorado: a escolha é a de
// hoje (LRU). Nunca pior que hoje.
func TestEngine_AllInCooldownIgnoresFilter(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.used(2) // LRU: 1 primeiro
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)
	f.refuseKey(t, 2, 403, kimiConcurrencyBody)

	mustResolveKey(t, f.resolveNewSession(t), 1, "todas em resfriamento → filtro ignorado, LRU de hoje")
	mustResolveKey(t, f.resolveNewSession(t), 2, "segunda resolução segue o LRU")
	if len(f.lru.picks) != 2 || excludeHas(f.lru.picks[0], 1) || excludeHas(f.lru.picks[0], 2) {
		t.Errorf("com o filtro ignorado o LRU não deveria excluir ninguém; picks = %v", f.lru.picks)
	}
}

// Mistura de filtros: uma em resfriamento e a outra cheia pela leitura →
// todas fora → ignorado (cota nunca recusa; resfriamento idem).
func TestEngine_CooldownPlusFullIgnoresFilter(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.enable(100)
	f.put(2, 100)
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	res := f.resolveNewSession(t)
	if res.Key.ID != 1 && res.Key.ID != 2 {
		t.Errorf("key_id = %d, want 1 ou 2 (todas filtradas → filtro ignorado)", res.Key.ID)
	}
}

// Sem resfriamento (ConcurrencyCooldown = 0) a recusa não marca nada: a
// não-penalização continua (o chain não chama OnKeyFailed), mas a sessão nova
// segue a escolha de hoje.
func TestEngine_CooldownDisabledMarksNothing(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.used(2) // LRU puro: 1 primeiro (determinístico)
	// Motor default: cooldown 0.
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)

	mustResolveKey(t, f.resolveNewSession(t), 1, "sem resfriamento a escolha é a de hoje")
	if n := f.cooldownEntries(); n != 0 {
		t.Errorf("mapa de resfriamento = %d entradas, want 0 (desligado)", n)
	}
}

// A recusa de concorrência nunca chega ao AutoDisableManager — nem com o
// engine real: contador de erros intocado (ResetCounter/RecordError não são
// chamados por este caminho). Prova pelo efeito: a chave nunca transita.
func TestEngine_ConcurrencyRefusalNeverReachesAutoDisable(t *testing.T) {
	f := newEngineFixture(t, 1)
	autoDisable, repo, _ := newAutoDisableManagerForTest(t, f.now)
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, autoDisable, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(time.Second))

	for i := 0; i < 10; i++ {
		f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, 1, engineTestProviderID,
			"kimi", 403, []byte(kimiConcurrencyBody))
	}
	if repo.transitions != 0 {
		t.Errorf("TransitionToAutoDisabled chamado %d vez(es), want 0 (recusa de concorrência não é erro da chave)", repo.transitions)
	}
}

// Auditoria de BORDA: duas recusas dentro do resfriamento geram UMA linha
// provider_key.cooldown — com a metadata fechada (reason rate_limited,
// trigger concurrency_limit, status, slug, camada concurrency, mensagem
// upstream sanitizada, duração); a métrica conta as DUAS. Fora do
// resfriamento, uma nova recusa gera nova linha.
func TestEngine_CooldownAuditEdgeTrigger(t *testing.T) {
	f := newEngineFixture(t, 1)
	f.enableCooldown(5 * time.Second)
	auditor := &fakeAuditor{}
	f.engine.SetTransitionAuditor(auditor)
	// Label única: o registry é global e compartilhado entre os testes do pacote.
	const slug = "kimi-edge-test"
	body := []byte("{\"error\":{\"message\":\"You've reached your concurrent request limit.\\nPlease retry.\",\"type\":\"access_terminated_error\"}}")

	before := concurrencyRefusalsCount(t, slug)
	for i := 0; i < 2; i++ {
		if err := f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, 1,
			engineTestProviderID, slug, 403, body); err != nil {
			t.Fatalf("OnKeyConcurrencyRefusal[%d]: %v", i, err)
		}
	}
	if got := concurrencyRefusalsCount(t, slug) - before; got != 2 {
		t.Errorf("aipp_key_concurrency_refusals_total{provider=%q} variou %v, want 2 (TODA recusa conta)", slug, got)
	}

	if got := countAuditEvents(auditor, AuditActionCooldown); got != 1 {
		t.Fatalf("eventos %s = %d, want 1 (auditoria de borda)", AuditActionCooldown, got)
	}
	if got := countAuditEvents(auditor, AuditActionAutoDisable); got != 0 {
		t.Errorf("eventos %s = %d, want 0", AuditActionAutoDisable, got)
	}

	auditor.mu.Lock()
	meta := auditor.metas[0]
	auditor.mu.Unlock()
	want := map[string]any{
		"reason":        "rate_limited",
		"trigger":       "concurrency_limit",
		"status_code":   403,
		"provider_slug": slug,
		"limit_layer":   LimitLayerConcurrency,
		"cooldown":      "5s",
	}
	for k, v := range want {
		if fmt.Sprint(meta[k]) != fmt.Sprint(v) {
			t.Errorf("metadata[%q] = %v, want %v", k, meta[k], v)
		}
	}
	msg, _ := meta["error_message"].(string)
	if msg == "" {
		t.Fatal("metadata[error_message] vazia, want mensagem upstream sanitizada")
	}
	if strings.ContainsAny(msg, "\n\t") {
		t.Errorf("metadata[error_message] deveria estar sanitizada (sem newline/tab): %q", msg)
	}
	if !strings.Contains(msg, "concurrent request limit") {
		t.Errorf("metadata[error_message] deveria preservar o texto upstream: %q", msg)
	}

	// Fora do resfriamento: nova entrada → nova linha.
	f.now = f.now.Add(5 * time.Second)
	f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, 1, engineTestProviderID, slug, 403, body)
	if got := countAuditEvents(auditor, AuditActionCooldown); got != 2 {
		t.Errorf("eventos %s = %d, want 2 (nova entrada em resfriamento)", AuditActionCooldown, got)
	}
}

// Auditoria falhando não afeta o resfriamento (best-effort) — e sem auditor
// nada acontece.
func TestEngine_CooldownAuditFailureIsBestEffort(t *testing.T) {
	f := newEngineFixture(t, 1)
	f.enableCooldown(5 * time.Second)
	f.engine.SetTransitionAuditor(&fakeAuditor{failErr: errors.New("audit down")})

	if err := f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, 1,
		engineTestProviderID, "kimi", 403, []byte(kimiConcurrencyBody)); err != nil {
		t.Fatalf("OnKeyConcurrencyRefusal com auditor falho: %v", err)
	}
	if f.cooldownEntries() != 1 {
		t.Errorf("resfriamento = %d entradas, want 1 (auditoria falha não derruba o resfriamento)", f.cooldownEntries())
	}
	mustResolveKey(t, f.resolveNewSession(t), 1, "sozinha, atende (filtro ignorado)")

	g := newEngineFixture(t, 1, 2)
	g.enableCooldown(5 * time.Second)
	g.refuseKey(t, 1, 403, kimiConcurrencyBody) // sem auditor
	mustResolveKey(t, g.resolveNewSession(t), 2, "sem auditor o resfriamento vale do mesmo jeito")
}

// A entrada em resfriamento emite uma linha de debug com key_id apenas —
// nunca o corpo upstream, nunca o valor da chave.
func TestEngine_CooldownLogsKeyOnly(t *testing.T) {
	var buf bytes.Buffer
	f := newEngineFixture(t, 1, 2)
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil,
		slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(5*time.Second),
	)

	if err := f.engine.OnKeyConcurrencyRefused(context.Background(), engineTestOrgID, 1,
		engineTestProviderID, "kimi", 403, []byte(kimiConcurrencyBody)); err != nil {
		t.Fatalf("OnKeyConcurrencyRefusal: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "key entered concurrency cooldown") || !strings.Contains(out, "key_id=1") {
		t.Errorf("linha de debug ausente ou sem key_id:\n%s", out)
	}
	if strings.Contains(out, "concurrent request limit") {
		t.Errorf("log não deveria carregar o corpo upstream:\n%s", out)
	}
	if strings.Contains(out, "secret-") {
		t.Errorf("log vazou segredo:\n%s", out)
	}
}

// =============================================================================
// Ocupação por chave na escolha (issue #67, RF-21, ADR-0020).
//
// A chave ocupada fica fora da sessão nova (acima, nos testes da #66 — o
// resfriamento virou a ocupação do KeySlots). Aqui o que a #67 acrescenta: a
// resolução carrega Saturated quando a escolha recai sobre uma ocupada (todas
// ocupadas), a afinidade ignora a ocupação mas informa, o teto de espera da
// chave viaja na resolução, e a ocupação com nível > 0 (nossas em-voo) só
// termina quando a vaga abre — não pelo tempo.
// =============================================================================

// sharedSlotsFixture reconstrói o motor do fixture com o KeySlots dado
// (compartilhado com o chain) e o hold da ocupação.
func (f *engineFixture) sharedSlotsFixture(slots *KeySlots, hold time.Duration) {
	f.cooldown = hold
	f.engine = NewRoutingEngine(f.deps, f.decrypt, f.lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }),
		WithConcurrencyCooldown(hold),
		WithSlotLimiter(slots),
	)
}

// Todas as candidatas ocupadas → o filtro é ignorado (escolha do LRU de
// hoje) e a resolução sai com Saturated = true — o chain espera na fila do
// provedor. Com uma livre, a escolha é ela e Saturated = false.
func TestEngine_AllSaturatedMarksResolution(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots(WithSlotsClock(func() time.Time { return f.now }))
	f.sharedSlotsFixture(slots, 5*time.Second)
	f.used(2) // LRU: 1 primeiro
	f.refuseKey(t, 1, 429, zaiConcurrency429)
	f.refuseKey(t, 2, 403, kimiConcurrencyBody)

	res := f.resolveNewSession(t)
	mustResolveKey(t, res, 1, "todas ocupadas → filtro ignorado, LRU de hoje")
	if !res.Saturated {
		t.Error("Saturated = false, want true (a escolha recaiu sobre uma ocupada)")
	}
	if res.ViaAffinity {
		t.Error("ViaAffinity = true, want false (sessão nova)")
	}

	// A chave 2 abre (hold expirado): a sessão nova volta a preferi-la e a
	// resolução não está mais ocupada.
	f.now = f.now.Add(6 * time.Second)
	res = f.resolveNewSession(t)
	if res.Saturated {
		t.Error("Saturated = true com a chave escolhida livre, want false")
	}
}

// Só uma ocupada: a escolha é a outra — e só ela — sem marca de ocupação.
func TestEngine_OneSaturatedPicksTheOtherUnmarked(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots()
	f.sharedSlotsFixture(slots, 5*time.Second)
	f.used(2)
	f.refuseKey(t, 1, 429, zaiConcurrency429)

	res := f.resolveNewSession(t)
	mustResolveKey(t, res, 2, "chave ocupada fica fora da sessão nova")
	if res.Saturated {
		t.Error("Saturated = true para a chave livre, want false")
	}
	if !slots.IsSaturated(1) {
		t.Error("a chave 1 deveria seguir ocupada no KeySlots compartilhado")
	}
}

// Afinidade ignora a ocupação: continua na chave lembrada — e a resolução
// informa que ela está ocupada, para o chain esperar nela (não migrar).
func TestEngine_AffinityResolutionReportsSaturated(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots(WithSlotsClock(func() time.Time { return f.now }))
	f.sharedSlotsFixture(slots, 5*time.Second)
	_ = f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3)
	f.refuseKey(t, 1, 429, zaiConcurrency429)

	res, err := f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, convKey, nil)
	if err != nil {
		t.Fatalf("ResolveKeyWithAffinity: %v", err)
	}
	mustResolveKey(t, res, 1, "afinidade não migra por ocupação")
	if !res.ViaAffinity {
		t.Error("ViaAffinity = false, want true")
	}
	if !res.Saturated {
		t.Error("Saturated = false, want true (a chave da afinidade está ocupada)")
	}

	// Vaga aberta: a resolução da afinidade deixa de estar ocupada.
	f.now = f.now.Add(6 * time.Second)
	res, _ = f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, convKey, nil)
	if res != nil && res.Saturated {
		t.Error("Saturated = true depois que a ocupação expirou, want false")
	}
}

// O teto de espera da chave viaja na resolução (cópia de
// ProviderKey.ConcurrencyWaitCap) em todos os caminhos de escolha; nil
// (teto global) quando a chave não tem.
func TestEngine_ResolutionCarriesConcurrencyWaitCap(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	cap := 90 * time.Second
	f.deps.keys[0].ConcurrencyWaitCap = &cap // chave 1 (ordem do fixture)

	res := f.resolveNewSession(t, 2) // fallback final: chave 1
	mustResolveKey(t, res, 1, "fallback")
	if res.ConcurrencyWaitCap == nil || *res.ConcurrencyWaitCap != cap {
		t.Errorf("ConcurrencyWaitCap = %v, want %v (fallback)", res.ConcurrencyWaitCap, cap)
	}
	res = f.resolveNewSession(t, 1) // fallback final: chave 2 (sem teto)
	mustResolveKey(t, res, 2, "fallback sem teto")
	if res.ConcurrencyWaitCap != nil {
		t.Errorf("ConcurrencyWaitCap = %v, want nil (chave sem teto)", *res.ConcurrencyWaitCap)
	}
	_ = f.affinity.Remember(context.Background(), engineTestUser, convKey, 1, 3)
	res, _ = f.engine.ResolveKeyWithAffinity(context.Background(), engineTestOrgID, engineTestUser,
		engineTestModel, convKey, nil)
	if res.ConcurrencyWaitCap == nil || *res.ConcurrencyWaitCap != cap {
		t.Errorf("ConcurrencyWaitCap = %v, want %v (afinidade)", res.ConcurrencyWaitCap, cap)
	}
}

// Ocupação com nível > 0 (a recusa veio das nossas em-voo) não expira pelo
// tempo: só a liberação abaixo do nível a encerra — o motor continua
// mandando sessão nova para a outra chave enquanto a vaga não abre.
func TestEngine_SaturatedByOwnInflightHeldUntilRelease(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	slots := NewKeySlots()
	f.sharedSlotsFixture(slots, 5*time.Second)
	f.used(2)

	release, _, err := slots.Acquire(context.Background(), 1, engineTestProviderID, 0)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	f.refuseKey(t, 1, 429, zaiConcurrency429) // nível 1 (a nossa em-voo)

	f.now = f.now.Add(time.Hour) // muito além do hold
	mustResolveKey(t, f.resolveNewSession(t), 2, "vaga não abriu: sessão nova longe da chave")
	if !slots.IsSaturated(1) {
		t.Fatal("ocupação com nível > 0 não deveria expirar pelo tempo")
	}

	release() // a nossa em-voo termina: inflight 0 < nível 1 → vaga aberta
	mustResolveKey(t, f.resolveNewSession(t), 1, "vaga aberta: a chave volta à escolha")
	if slots.IsSaturated(1) {
		t.Error("ocupação deveria ter terminado com a liberação")
	}
}

// Sem KeySlots compartilhado o motor mantém um próprio: a ocupação vale do
// mesmo jeito (é o resfriamento da #66) — e o em-voo de ninguém é contado.
func TestEngine_PrivateKeySlotsKeepsCooldown(t *testing.T) {
	f := newEngineFixture(t, 1, 2)
	f.enableCooldown(5 * time.Second)
	f.used(2)
	f.refuseKey(t, 1, 403, kimiConcurrencyBody)
	mustResolveKey(t, f.resolveNewSession(t), 2, "ocupação própria do motor vale")
	f.now = f.now.Add(6 * time.Second)
	mustResolveKey(t, f.resolveNewSession(t), 1, "expirada, volta")
}

// A recusa registra a ocupação com o nível CERTO quando o KeySlots é
// compartilhado: o em-voo no momento da recusa, depois da liberação da
// recusada (o chain libera antes de avisar o motor).
func TestEngine_ConcurrencyRefusalLevelIsInflightAfterRelease(t *testing.T) {
	f := newEngineFixture(t, 1)
	slots := NewKeySlots()
	f.sharedSlotsFixture(slots, time.Hour)
	slots.NoteProvider(engineTestProviderID, "test")

	// Duas em-voo nossas (a recusada já foi liberada pelo chain).
	release1, _, _ := slots.Acquire(context.Background(), 1, engineTestProviderID, 0)
	release2, _, _ := slots.Acquire(context.Background(), 1, engineTestProviderID, 0)
	f.refuseKey(t, 1, 429, zaiConcurrency429)

	slots.mu.Lock()
	level := slots.keyLocked(1, engineTestProviderID).level
	slots.mu.Unlock()
	if level != 2 {
		t.Errorf("nível da ocupação = %d, want 2 (em-voo no momento da recusa)", level)
	}

	// Uma das em-voo termina: inflight 1 < nível 2 → a vaga abriu (o nível
	// é o em-voo na recusa; qualquer conclusão abaixo dele é vaga real).
	release1()
	if slots.IsSaturated(1) {
		t.Error("inflight 1 < nível 2: a vaga abriu, a ocupação deveria ter terminado")
	}
	release2()
	if n := slots.Inflight(1); n != 0 {
		t.Errorf("Inflight = %d, want 0", n)
	}
}
