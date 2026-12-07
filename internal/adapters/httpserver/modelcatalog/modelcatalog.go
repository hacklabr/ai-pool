// Package modelcatalog converte o catálogo local de modelos (domain.Model)
// para os formatos consumidos pelos clientes do pool.
//
// Extraído de admin/invite.go (activeModels) para ser compartilhado entre o
// aceite de convite (admin) e o endpoint agregado GET /v1/models (proxy,
// variante ?format=opencode) sem import cycle e sem poluir o domain (RF-12,
// RF-13, ADR-0015).
package modelcatalog

import (
	"github.com/hacklabr/ai-pool/internal/domain"
)

// OpenCodeModelsMap converte modelos para o schema V1 (legado) esperado pelo
// OpenCode (provider.{id}.models.{model}) — para o OpenCode V2 use
// OpenCodeModelsMapV2 (ADR-0018):
//
//	{ "<model-name>": { "name": <display>, "modalities"?: {...}, "limit": {...},
//	                    "reasoning"?: true, "variants"?: {...} } }
//
// Apenas modelos ativos entram no mapa. Modelos multimodais incluem o bloco
// "modalities" no formato esperado pelo @ai-sdk/openai-compatible.
//
// O bloco "limit" é SEMPRE emitido com "context" E "output" (issue #29): o
// OpenCode valida limit.output como obrigatório em todo modelo do provider
// openai-compatible — omiti-lo produz uma config inválida que impede o
// OpenCode de iniciar. Quando o catálogo não conhece o valor (campo nulo),
// aplicamos DEFAULTS CONSERVADORES para garantir validade — são fallbacks de
// schema, não verdades sobre o modelo:
//   - context: DefaultContextWindow (128K)
//   - output:  DefaultOutputLimit (32K)
//
// Variações de reasoning effort (low/high/max — ADR-0017): modelos com
// ReasoningEfforts preenchidos ganham "reasoning": true e um bloco
// "variants" com uma variante por nível ("options": {"reasoningEffort": X}).
// O OpenCode envia o effort como parâmetro reasoning_effort do request — o
// proxy NÃO precisa reescrever o body (ids sintéticos glm-5.3-max ficariam
// no caminho quente e violariam a regra de bytes originais).
//
// Chave do mapa = Model.Name. Se houver nomes repetidos na entrada, a ÚLTIMA
// ocorrência vence — callers que precisam de precedência (ex.: "primeiro
// provider ativo vence") devem pré-filtrar/deduplicar a lista.

// DefaultContextWindow é o fallback de schema quando o catálogo não conhece
// a janela de contexto do modelo (128K — típico de modelos atuais).
const DefaultContextWindow = 131072

// DefaultOutputLimit é o fallback de schema quando o catálogo não conhece o
// limite de saída (32K — piso seguro; exceder o real truncaria respostas,
// ficar abaixo só limita o máximo por resposta).
const DefaultOutputLimit = 32768

// displayName resolve o nome de exibição (DisplayName com fallback para Name).
func displayName(m domain.Model) string {
	if m.DisplayName != nil && *m.DisplayName != "" {
		return *m.DisplayName
	}
	return m.Name
}

// limitMap monta o bloco "limit" COMPLETO e sempre presente (issue #29): o
// OpenCode exige limit.output — config sem ele é rejeitada no startup.
// Valores desconhecidos caem nos defaults conservadores de schema.
func limitMap(m domain.Model) map[string]any {
	context := DefaultContextWindow
	if m.ContextWindow != nil && *m.ContextWindow > 0 {
		context = *m.ContextWindow
	}
	output := DefaultOutputLimit
	if m.OutputLimit != nil && *m.OutputLimit > 0 {
		output = *m.OutputLimit
	}
	return map[string]any{"context": context, "output": output}
}

func OpenCodeModelsMap(models []domain.Model) map[string]any {
	out := make(map[string]any, len(models))
	for _, m := range models {
		if !m.IsActive {
			continue
		}
		model := map[string]any{"name": displayName(m)}
		if m.IsMultimodal() {
			model["modalities"] = map[string]any{
				"input":  []string{"text", "image"},
				"output": []string{"text"},
			}
		}
		model["limit"] = limitMap(m)

		// Variações de effort (ADR-0017): uma variant por nível suportado.
		// O OpenCode alterna entre elas no picker (keybind variant_cycle)
		// e envia como reasoningEffort no request.
		if len(m.ReasoningEfforts) > 0 {
			model["reasoning"] = true
			variants := make(map[string]any, len(m.ReasoningEfforts))
			for _, e := range m.ReasoningEfforts {
				variants[e] = map[string]any{
					"options": map[string]any{"reasoningEffort": e},
				}
			}
			model["variants"] = variants
		}
		out[m.Name] = model
	}
	return out
}

// OpenCodeModelsMapV2 converte modelos para o schema do OpenCode V2
// (providers.{id}.models.{model}) — ADR-0018:
//
//	{ "<model-name>": { "name": <display>, "capabilities"?: {...},
//	                    "limit": {...}, "variants"?: [...] } }
//
// Diferenças em relação ao V1 (OpenCodeModelsMap):
//   - "modalities" vira "capabilities": {"tools": true, "input": [...], "output": [...]}
//   - "reasoning": true vira "capabilities.reasoning": {"supported": true}
//   - "variants" vira ARRAY [{"id": effort, "settings": {"reasoningEffort": effort}}]
//     (no V1 era um objeto indexado pelo effort, com "options" em vez de "settings").
//
// Motivo: o OpenCode V2 DESCARTA o provider inteiro como malformado quando
// encontra campos V1 misturados num bloco "providers" (log: "configuration
// normalization diagnostic ... skipped malformed recognized value"), fazendo
// o provider sumir do seletor de modelos. Nenhum campo V1 é emitido aqui.
//
// As regras de limit (sempre completo, defaults da issue #29), DisplayName,
// filtro de inativos e dedup (última ocorrência vence) são as mesmas do V1.
func OpenCodeModelsMapV2(models []domain.Model) map[string]any {
	out := make(map[string]any, len(models))
	for _, m := range models {
		if !m.IsActive {
			continue
		}
		model := map[string]any{"name": displayName(m)}
		capabilities := map[string]any{}
		if m.IsMultimodal() {
			capabilities["tools"] = true
			capabilities["input"] = []string{"text", "image"}
			capabilities["output"] = []string{"text"}
		}
		if len(m.ReasoningEfforts) > 0 {
			capabilities["reasoning"] = map[string]any{"supported": true}
			variants := make([]map[string]any, 0, len(m.ReasoningEfforts))
			for _, e := range m.ReasoningEfforts {
				variants = append(variants, map[string]any{
					"id":       e,
					"settings": map[string]any{"reasoningEffort": e},
				})
			}
			model["variants"] = variants
		}
		if len(capabilities) > 0 {
			model["capabilities"] = capabilities
		}
		model["limit"] = limitMap(m)
		out[m.Name] = model
	}
	return out
}

// Entry é um modelo ativo de um provider ativo, pronto para serialização no
// formato OpenAI de listagem (GET /v1/models).
type Entry struct {
	Name         string
	ProviderSlug string
	CreatedUnix  int64
}

// OpenAIList serializa entradas no formato OpenAI:
//
//	{"object":"list","data":[{"id":...,"object":"model","created":...,"owned_by":...}]}
//
// data é sempre um array (possivelmente vazio), nunca null.
func OpenAIList(entries []Entry) map[string]any {
	data := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		data = append(data, map[string]any{
			"id":       e.Name,
			"object":   "model",
			"created":  e.CreatedUnix,
			"owned_by": e.ProviderSlug,
		})
	}
	return map[string]any{"object": "list", "data": data}
}
