package routing

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/hacklabr/ai-pool/internal/domain"
	"github.com/hacklabr/ai-pool/internal/observability"
)

// =============================================================================
// FailoverChain — orquestrador STATEFUL externo ao pipeline (spec §3.2.3).
//
// Diferença crítica vs uma "policy no pipeline": o failover mantém ESTADO entre
// tentativas (chaves já tentadas, contagem de tentativas, decisão de parar).
// O pipeline de policies (HealthFilter, LRU, Affinity) é stateless por request;
// o FailoverChain INVOCa o pipeline (via RoutingEngine.ResolveKeyWithAffinity)
// múltiplas vezes com `exclude` crescente.
//
// Fluxo:
//
//	triedKeys = []
//	loop:
//	  if ctx acabou: return ctx.Err()  (não penaliza ninguém)
//	  resolution = engine.ResolveKeyWithAffinity(ctx, ..., exclude=triedKeys)
//	  if resolution == nil (ErrNoKeysAvailable):
//	    return ErrAllKeysExhausted
//	  resp, err = sendUpstream(resolution)
//	  if err (network):
//	    if ctx acabou: return ctx.Err()  (era o cliente saindo, não a chave)
//	    classify = FailureRetryable
//	  else:
//	    classify = ClassifyStatusCode(resp.Status)
//	  switch classify:
//	  case FailureNone:
//	    committed, herr = HandleResponse(resp)
//	    if herr != nil && ctx acabou: return ctx.Err()
//	    if herr != nil && !committed: OnKeyFailed(0, herr) + triedKeys + backoff + continue
//	    if herr != nil &&  committed: OnKeyFailed(status); return ERR (terminal)
//	    engine.OnKeySucceeded(...)
//	    return SUCCESS
//	  case FailureClient (400/404/413):
//	    // NÃO há failover — resposta do provedor é repassada ao cliente.
//	    copy resposta (committed)
//	    return SUCCESS_WITH_CLIENT_ERROR
//	  case FailureRetryable (401/403/429/5xx):
//	    // Failover!
//	    if recusa de concorrência (IsConcurrencyRefusal, #66):
//	      engine.OnKeyConcurrencyRefused(...)   // NÃO é erro da chave
//	    else:
//	      engine.OnKeyFailed(...)
//	    triedKeys.append(resolution.Key.ID)
//	    backoff.Wait(attempt)
//	    continue
//
// IMPORTANTE — Streaming SSE (spec §3.2.1) e cancelamento (#43):
//   - "Committed" = cliente já recebeu pelo menos 1 chunk útil (status 2xx OU
//     qualquer byte da resposta). Após commit, NÃO há failover transparente.
//   - O chain faz UMA decisão crítica por iteração:
//     (a) Pegou resposta. Status não-2xx? → classifica status → failover/client.
//     (b) Status 2xx? → faz streaming; se streaming falha APÓS commit → terminal;
//         ANTES do commit (cliente ainda esperando) → tenta a próxima chave.
//   - Antes do commit: pode trocar de chave. Após commit: qualquer erro é final.
//   - Contexto cancelado (cliente desconectou / overall estourou) NUNCA é
//     erro da chave: não chama OnKeyFailed nem tenta outra chave — só
//     devolve ctx.Err() (RF-03: o auto-disable conta só erros do provedor).
//
// Backoff (spec §3.2.3):
//   - Exponencial com FULL JITTER (crypto/rand — spec exige).
//   - delay = min(cap, base * 2^attempt) * rand(0,1)
//   - Defaults: base=200ms, cap=5s. Configurável via BackoffConfig.
// =============================================================================

// BackoffConfig parametriza o backoff exponencial entre tentativas de failover.
type BackoffConfig struct {
	Base        time.Duration // default 200ms
	Cap         time.Duration // default 5s
	MaxAttempts int           // default 0 = ilimitado (até esgotar chaves)
}

// DefaultBackoffConfig retorna defaults da spec.
func DefaultBackoffConfig() BackoffConfig {
	return BackoffConfig{
		Base: 200 * time.Millisecond,
		Cap:  5 * time.Second,
	}
}

// Delay calcula o próximo delay com exponential + full jitter (crypto/rand).
// attempt é o número da tentativa falha (0-indexed).
func (b BackoffConfig) Delay(attempt int) time.Duration {
	// exponential: base * 2^attempt, capped.
	exp := time.Duration(int64(b.Base) * int64(math.Pow(2, float64(attempt))))
	if exp > b.Cap || exp <= 0 {
		exp = b.Cap
	}
	// full jitter: rand uniforme em [0, exp).
	jitterInt, _ := randInt63n(int64(exp))
	return time.Duration(jitterInt)
}

// randInt63n retorna um int64 aleatório em [0, n) usando crypto/rand.
// n DEVE ser > 0.
func randInt63n(n int64) (int64, error) {
	if n <= 0 {
		return 0, fmt.Errorf("randInt63n: n must be > 0, got %d", n)
	}
	// Rejection sampling para evitar bias de módulo.
	max := uint64(math.MaxInt64) - (math.MaxInt64 % uint64(n))
	for {
		var buf [8]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return 0, err
		}
		v := binary.LittleEndian.Uint64(buf[:])
		v &= (1 << 63) - 1 // zera bit de sinal → int64 positivo
		if v < max {
			return int64(v) % n, nil
		}
	}
}

// =============================================================================
// SendUpstreamFunc — porta para envio ao provedor.
// Abstraída para permitir testes com httptest sem depender do http.Client real.
// =============================================================================

// UpstreamOutcome é o resultado de uma tentativa de envio ao upstream.
type UpstreamOutcome struct {
	// Resp é a resposta HTTP recebida (pode ser nil em erro de rede).
	// Caller DEVE fechar resp.Body se não-nil.
	Resp *http.Response
	// Err é erro de rede/io (nil se Resp recebida).
	Err error
}

// SendUpstreamFunc envia um request ao upstream e retorna o outcome.
// Implementação real: http.Client.Do.
type SendUpstreamFunc func(ctx context.Context, req *http.Request) UpstreamOutcome

// =============================================================================
// FailoverResult — resultado de uma execução do chain.
// =============================================================================

// FailoverResult é retornado pelo FailoverChain.Execute.
type FailoverResult struct {
	// Outcome da última tentativa (sucesso OU erro final).
	LastOutcome UpstreamOutcome
	// TriedKeyIDs lista todas as chaves tentadas (para logging/métricas).
	TriedKeyIDs []domain.ID
	// Attempts número total de tentativas.
	Attempts int
	// Committed indica se algo foi escrito ao cliente (não há mais rollback).
	Committed bool
	// Err é o erro final (nil em sucesso, erro em esgotamento/abort).
	Err error
}

// =============================================================================
// FailoverChain — o orquestrador.
// =============================================================================

// FailoverChain orquestra múltiplas tentativas ao upstream em caso de erros
// classificados como retryable.
type FailoverChain struct {
	engine  domain.RoutingEngine
	backoff BackoffConfig
	logger  *slog.Logger
	now     func() time.Time
}

// NewFailoverChain cria o orquestrador.
func NewFailoverChain(
	engine domain.RoutingEngine,
	backoff BackoffConfig,
	logger *slog.Logger,
) *FailoverChain {
	return &FailoverChain{
		engine:  engine,
		backoff: backoff,
		logger:  logger,
		now:     time.Now,
	}
}

// ExecuteOptions parâmetros para uma execução do chain.
type ExecuteOptions struct {
	OrgID           domain.OrganizationID
	UserID          domain.ID
	Model           string
	ConversationKey string
	// MessageCount é o número de mensagens no request atual (usado para
	// AffinityStore.Remember após sucesso).
	MessageCount int
	ProviderSlug string // provider do request atual (para OnKeyFailed/ErrorParser)

	// BuildRequest é callback que monta o http.Request para uma tentativa,
	// dado o KeyResolution selecionado. O caller (proxy) usa isto para
	// construir o request com Authorization, User-Agent, body ORIGINAL etc.
	// O request deve usar o context recebido (que inclui timeouts).
	BuildRequest func(ctx context.Context, resolution *domain.KeyResolution) (*http.Request, error)

	// HandleResponse é callback que processa a resposta do upstream.
	// Deve fazer commit ao cliente (WriteHeader/Write) se necessário. O
	// chain fecha resp.Body depois da chamada. Retorna:
	//   - committed: true se algo foi escrito ao cliente.
	//   - err: erro durante o processamento (nil em sucesso).
	// Pode ser chamado mais de uma vez (uma por tentativa que chegue a 2xx):
	// com committed=false e err != nil, o chain penaliza a chave e tenta a
	// próxima; com committed=true, o resultado é terminal. Cancelamento do
	// contexto não é tratado aqui — o chain checa ctx.Err() antes de decidir.
	HandleResponse func(ctx context.Context, resp *http.Response, resolution *domain.KeyResolution) (committed bool, err error)
}

// Execute executa o chain de failover.
//
// Pré-condições:
//   - O body do request JÁ FOI lido e está disponível para BuildRequest.
//   - O contexto recebido inclui o timeout overall (caller é responsável).
//
// Pós-condições:
//   - Em sucesso (FailureNone ou FailureClient): outcome.Resp.Body já fechado
//     pelo chain. Cliente recebeu a resposta.
//   - Em esgotamento: retorna FailoverResult.Err = ErrAllKeysExhausted.
//   - Em abort (committed then error): retorna FailoverResult.Err com Committed=true.
//   - Contexto cancelado/expirado em qualquer ponto (antes, durante ou depois
//     do envio): retorna FailoverResult.Err = ctx.Err() SEM wrap e NÃO chama
//     OnKeyFailed — cancelamento do cliente não conta para o auto-disable
//     (#43, RF-03). O proxy distingue via errors.Is(err, context.Canceled).
//   - 2xx que falha antes do commit com o contexto vivo: OnKeyFailed +
//     próxima chave (RF-01: só não há failover após o primeiro chunk útil).
func (fc *FailoverChain) Execute(
	ctx context.Context,
	opts ExecuteOptions,
	send SendUpstreamFunc,
) FailoverResult {
	var (
		triedKeys []domain.ID
		attempts  int
	)

	for {
		// Guarda de contexto (#43): o cliente já desconectou ou o overall já
		// estourou. Não há o que tentar — resolver chave ou enviar ao upstream
		// seria desperdício, e a falha resultante contaria como erro de uma
		// chave saudável. Err SEM wrap (errors.Is(err, context.Canceled)
		// funciona no proxy).
		if err := ctx.Err(); err != nil {
			return FailoverResult{TriedKeyIDs: triedKeys, Attempts: attempts, Err: err}
		}

		// Limite de tentativas (se configurado) — conta apenas tentativas que
		// realmente enviaram ao upstream (não iterações que falharam em resolver).
		if fc.backoff.MaxAttempts > 0 && attempts >= fc.backoff.MaxAttempts {
			fc.logger.Warn("failover: max attempts reached",
				"attempts", attempts, "tried", len(triedKeys))
			return FailoverResult{
				TriedKeyIDs: triedKeys,
				Attempts:    attempts,
				Err:         ErrAllKeysExhausted,
			}
		}

		// 1. Resolve próxima chave (excluindo já tentadas).
		resolution, err := fc.engine.ResolveKeyWithAffinity(
			ctx, opts.OrgID, opts.UserID, opts.Model,
			opts.ConversationKey, triedKeys,
		)
		if err != nil {
			if errors.Is(err, domain.ErrNoKeysAvailable) || errors.Is(err, domain.ErrModelNotFound) {
				fc.logger.Info("failover: no more keys",
					"attempts", attempts, "tried", len(triedKeys),
					"err", err)
				return FailoverResult{
					TriedKeyIDs: triedKeys,
					Attempts:    attempts,
					Err:         ErrAllKeysExhausted,
				}
			}
			// Erro inesperado do engine (DB, decrypt).
			return FailoverResult{
				TriedKeyIDs: triedKeys,
				Attempts:    attempts,
				Err:         fmt.Errorf("engine resolve: %w", err),
			}
		}

		// Resolução OK — incrementa contador de tentativas (uma tentativa ao upstream).
		attempts++

		// === Instrumentação Prometheus (F11) ===
		// Uma tentativa ao upstream = um inc em failover_attempts_total.
		// Prefere o slug REAL do provider da resolução (issue #19, de-quebra:
		// antes usava opts.ProviderSlug, que o wrapper passava vazio); o helper
		// sanitiza vazio para "unknown".
		observability.IncFailoverAttempt(attemptSlug(opts.ProviderSlug, resolution))

		// 2. Monta request ao upstream com a chave selecionada.
		req, err := opts.BuildRequest(ctx, resolution)
		if err != nil {
			// Erro de construção é terminal (provavelmente body inválido etc.).
			return FailoverResult{
				TriedKeyIDs: triedKeys, Attempts: attempts, Err: fmt.Errorf("build request: %w", err),
			}
		}

		// 3. Envia ao upstream.
		outcome := send(ctx, req)

		// 4. Classifica o resultado.
		//    (a) Erro de rede/io → retryable.
		//    (b) Status HTTP recebido → classifica status.
		var kind FailureKind
		var statusCode int
		if outcome.Err != nil {
			kind = FailureRetryable
			fc.logger.Debug("failover: upstream network error",
				"key_id", resolution.Key.ID, "err", outcome.Err)
		} else if outcome.Resp != nil {
			statusCode = outcome.Resp.StatusCode
			kind = ClassifyStatusCode(statusCode)
		} else {
			// Inconsistência: nem erro nem resp. Trata como terminal.
			return FailoverResult{
				TriedKeyIDs: triedKeys, Attempts: attempts,
				Err: errors.New("upstream returned neither response nor error"),
			}
		}

		// 5. Decisão por categoria.
		switch kind {
		case FailureNone:
			// Sucesso (2xx). Processa resposta (commit ao cliente).
			committed, herr := opts.HandleResponse(ctx, outcome.Resp, resolution)
			// HandleResponse consumiu o que precisava; o chain só fecha (o
			// porquê de não drenar está em closeBody).
			closeBody(outcome.Resp)

			if herr == nil {
				// Sucesso real — notifica engine.
				_ = fc.engine.OnKeySucceeded(ctx, opts.OrgID, opts.UserID,
					opts.ConversationKey, resolution.Key.ID, opts.MessageCount)
				return FailoverResult{
					LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
					Committed: committed,
				}
			}

			// HandleResponse falhou. Antes de qualquer penalização: contexto
			// acabou (cliente desconectou durante o stream ou o overall
			// estourou) não é erro da chave — só propaga, sem OnKeyFailed e
			// sem failover (#43).
			if ctxErr := ctx.Err(); ctxErr != nil {
				triedKeys = append(triedKeys, resolution.Key.ID)
				return FailoverResult{
					LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
					Committed: committed, Err: ctxErr,
				}
			}

			if !committed {
				// 2xx que falhou ANTES do primeiro byte ao cliente, com o
				// cliente ainda esperando: o provedor aceitou o request e não
				// entregou nada (ex.: first-byte timeout). É erro DELE —
				// penaliza a chave e tenta a próxima (RF-01: só não há
				// failover após o primeiro chunk útil).
				//
				// statusCode=0 de propósito: um "200" gravaria status_code:
				// 200 numa transição auto_disabled (mentira no audit); com 0,
				// ClassifyLimitLayer cai em "other" e a mensagem do erro do
				// stream vai no errBody para o parser/sanitizador registrar a
				// causa real.
				var stop *FailoverResult
				if triedKeys, stop = fc.penalizeAndBackoff(ctx, opts, resolution, outcome,
					0, []byte(herr.Error()), triedKeys, attempts); stop != nil {
					return *stop
				}
				continue
			}

			// Falha APÓS o commit com contexto vivo: o provedor quebrou no
			// meio do stream. Terminal — o cliente já recebeu bytes, não há
			// failover transparente — e a chave é penalizada.
			_ = fc.engine.OnKeyFailed(ctx, opts.OrgID, resolution.Key.ID,
				resolution.Provider.ID, attemptSlug(opts.ProviderSlug, resolution), statusCode, nil)
			return FailoverResult{
				LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
				Committed: committed, Err: fmt.Errorf("handle success response: %w", herr),
			}

		case FailureClient:
			// 400/404/413 — resposta do provedor É repassada ao cliente.
			// Não há failover (erro é do cliente, mesmo com outra chave).
			committed, herr := opts.HandleResponse(ctx, outcome.Resp, resolution)
			if outcome.Resp != nil && outcome.Resp.Body != nil {
				_, _ = io.Copy(io.Discard, outcome.Resp.Body)
				outcome.Resp.Body.Close()
			}
			if herr != nil && !committed {
				return FailoverResult{
					LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
					Err: fmt.Errorf("handle client error response: %w", herr),
				}
			}
			return FailoverResult{
				LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
				Committed: true, // resposta foi repassada (committed implicitamente)
			}

		case FailureRetryable:
			// 401/403/429/5xx/network — FAIL OVER.
			//
			// Cancelamento não é erro da chave (#43): um "erro de rede" aqui
			// pode ser só o ctx do cliente morto (o http.Client devolve
			// context.Canceled quando o cliente desconecta ou o overall
			// estoura). Checa o contexto ANTES de penalizar.
			if ctxErr := ctx.Err(); ctxErr != nil {
				closeBody(outcome.Resp)
				triedKeys = append(triedKeys, resolution.Key.ID)
				return FailoverResult{
					LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
					Err: ctxErr,
				}
			}

			// Captura body para AutoDisableManager.ErrorParser (best-effort).
			errBody := readErrorBody(outcome.Resp)
			slug := attemptSlug(opts.ProviderSlug, resolution)

			// Recusa por limite de requisições simultâneas (issue #66, RF-20):
			// o provedor pede que as requisições em curso terminem — não é
			// erro da chave. Não passa por OnKeyFailed (não conta para o
			// auto-disable, não dispara a espera progressiva); o engine marca
			// o resfriamento curto e a requisição segue pela próxima chave,
			// como hoje (exclusão + backoff). Status 0 (falha de stream sem
			// status) nunca casa: segue penalizando, como antes.
			var stop *FailoverResult
			if IsConcurrencyRefusal(slug, statusCode, errBody) {
				_ = fc.engine.OnKeyConcurrencyRefused(ctx, opts.OrgID, resolution.Key.ID,
					resolution.Provider.ID, slug, statusCode, errBody)
				if triedKeys, stop = fc.excludeAndBackoff(ctx, resolution, outcome, triedKeys, attempts); stop != nil {
					return *stop
				}
				continue
			}

			// Registra erro (pode disparar auto-disable) + backoff + próxima.
			if triedKeys, stop = fc.penalizeAndBackoff(ctx, opts, resolution, outcome,
				statusCode, errBody, triedKeys, attempts); stop != nil {
				return *stop
			}
			continue

		case FailureStreamCommitted:
			// Erro após commit — terminal. Cliente recebeu parte da resposta.
			return FailoverResult{
				LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
				Committed: true,
				Err:       ErrFailoverAborted,
			}
		}
	}
}

// attemptSlug retorna o slug do provider da tentativa: prefere o slug REAL da
// resolução (issue #19, de-quebra: permite parsing provider-aware no
// OnKeyFailed/ClassifyLimitLayer); fallback para opts.ProviderSlug (legado).
func attemptSlug(fallback string, resolution *domain.KeyResolution) string {
	if resolution != nil && resolution.Provider.Slug != "" {
		return resolution.Provider.Slug
	}
	return fallback
}

// penalizeAndBackoff fecha o ciclo de um failover legítimo — falha do
// provedor com o contexto vivo — e é o único lugar onde OnKeyFailed é seguido
// de uma nova tentativa:
//
//  1. registra a falha na chave (alimenta o auto-disable);
//  2. exclui a chave das próximas resoluções (triedKeys);
//  3. espera o backoff, interrompível pelo cancelamento.
//
// Passos 2 e 3 vivem em excludeAndBackoff — a recusa de concorrência
// (issue #66) usa só eles, sem o passo 1.
//
// Retorna next (triedKeys atualizado) e stop: nil quando o chain deve seguir
// para a próxima tentativa, ou o resultado terminal se o contexto acabar
// durante a espera. Err de contexto vai SEM wrap, para errors.Is(err,
// context.Canceled) funcionar no proxy (#43).
func (fc *FailoverChain) penalizeAndBackoff(
	ctx context.Context,
	opts ExecuteOptions,
	resolution *domain.KeyResolution,
	outcome UpstreamOutcome,
	statusCode int,
	errBody []byte,
	triedKeys []domain.ID,
	attempts int,
) (next []domain.ID, stop *FailoverResult) {
	// Registra erro (pode disparar auto-disable).
	_ = fc.engine.OnKeyFailed(ctx, opts.OrgID, resolution.Key.ID,
		resolution.Provider.ID, attemptSlug(opts.ProviderSlug, resolution), statusCode, errBody)
	return fc.excludeAndBackoff(ctx, resolution, outcome, triedKeys, attempts)
}

// excludeAndBackoff é a parte de toda nova tentativa depois de uma falha do
// provedor: exclui a chave das próximas resoluções (triedKeys) e espera o
// backoff, interrompível pelo cancelamento. Mesmo contrato de retorno de
// penalizeAndBackoff.
func (fc *FailoverChain) excludeAndBackoff(
	ctx context.Context,
	resolution *domain.KeyResolution,
	outcome UpstreamOutcome,
	triedKeys []domain.ID,
	attempts int,
) (next []domain.ID, stop *FailoverResult) {
	triedKeys = append(triedKeys, resolution.Key.ID)

	// Backoff antes da próxima tentativa (respeitando cancelamento).
	delay := fc.backoff.Delay(attempts - 1)
	select {
	case <-ctx.Done():
		return triedKeys, &FailoverResult{
			LastOutcome: outcome, TriedKeyIDs: triedKeys, Attempts: attempts,
			Err: ctx.Err(),
		}
	case <-time.After(delay):
	}
	return triedKeys, nil
}

// readErrorBody lê até 4 KB do corpo de uma resposta de erro (material para
// o AutoDisableManager.ErrorParser) e fecha o body. Best-effort: corpo
// maior é truncado e erro de leitura é ignorado.
func readErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return errBody
}

// closeBody fecha o corpo de uma resposta que HandleResponse já processou.
//
// Não drena o restante de propósito. Depois de um timeout (first-byte/idle)
// ou de um erro de escrita ao cliente, a goroutine leitora do SSE pode estar
// presa em Body.Read num provedor que parou de responder; um Read a partir do
// chain esperaria atrás dela até o overall timeout — exatamente o cenário em
// que o failover precisa ser imediato (#43). Close não bloqueia, libera essa
// leitora e descarta a conexão (que não seria reutilizável de qualquer
// forma). No sucesso o corpo já foi lido até o EOF, então fechar basta para o
// transporte reutilizar a conexão.
func closeBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}
