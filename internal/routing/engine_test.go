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

// build cria o motor com o LRU dado (nil para exercitar só o fallback final).
func (f *engineFixture) build(lru domain.LRUStore) *RoutingEngine {
	return NewRoutingEngine(f.deps, f.decrypt, lru, f.affinity, nil, discardLogger(),
		WithEngineClock(func() time.Time { return f.now }))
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
