package modelcatalog

import (
	"testing"

	"github.com/hacklabr/ai-pool/internal/domain"
)

func intPtr(v int) *int { return &v }

func strPtr(v string) *string { return &v }

// TestOpenCodeModelsMap: conversão para o schema OpenCode — filtra inativos,
// usa DisplayName, emite modalities só para multimodal; limit é SEMPRE
// emitido com context+output completos (issue #29: o OpenCode exige
// limit.output; modelos sem spec conhecida recebem defaults conservadores).
func TestOpenCodeModelsMap(t *testing.T) {
	models := []domain.Model{
		{Name: "plain", IsActive: true},
		{Name: "rich", DisplayName: strPtr("Rich Model"), ContextWindow: intPtr(128000),
			OutputLimit: intPtr(4096), Modalities: []string{"text", "image"}, IsActive: true},
		{Name: "ctx-only", ContextWindow: intPtr(32000), IsActive: true},
		{Name: "off", IsActive: false},
	}

	out := OpenCodeModelsMap(models)
	if len(out) != 3 {
		t.Fatalf("len = %d, want 3 (inactive excluded)", len(out))
	}
	if _, ok := out["off"]; ok {
		t.Error("inactive model should be excluded")
	}

	plain := out["plain"].(map[string]any)
	if plain["name"] != "plain" {
		t.Errorf("plain name = %v, want 'plain'", plain["name"])
	}
	limitP := plain["limit"].(map[string]any)
	if limitP["context"] != DefaultContextWindow || limitP["output"] != DefaultOutputLimit {
		t.Errorf("plain limit = %v, want defaults {context:%d output:%d}",
			limitP, DefaultContextWindow, DefaultOutputLimit)
	}
	if _, ok := plain["modalities"]; ok {
		t.Error("plain should not have modalities")
	}

	rich := out["rich"].(map[string]any)
	if rich["name"] != "Rich Model" {
		t.Errorf("rich name = %v, want DisplayName", rich["name"])
	}
	limit := rich["limit"].(map[string]any)
	if limit["context"] != 128000 || limit["output"] != 4096 {
		t.Errorf("rich limit = %v, want {context:128000 output:4096}", limit)
	}
	if _, ok := rich["modalities"]; !ok {
		t.Error("rich (multimodal) should have modalities")
	}

	ctxOnly := out["ctx-only"].(map[string]any)
	limit2 := ctxOnly["limit"].(map[string]any)
	if limit2["context"] != 32000 {
		t.Errorf("ctx-only limit.context = %v, want 32000", limit2["context"])
	}
	if limit2["output"] != DefaultOutputLimit {
		t.Errorf("ctx-only limit.output = %v, want default %d (schema validity, issue #29)",
			limit2["output"], DefaultOutputLimit)
	}
}

// TestOpenCodeModelsMap_Variants: modelos com ReasoningEfforts ganham
// "reasoning": true + uma variant por nível (reasoningEffort) — as
// "variações" do modelo (ADR-0017). Sem efforts → sem os blocos.
func TestOpenCodeModelsMap_Variants(t *testing.T) {
	models := []domain.Model{
		{Name: "kimi-k3", ReasoningEfforts: []string{"low", "high", "max"}, IsActive: true},
		{Name: "glm-4.5", IsActive: true},
	}

	out := OpenCodeModelsMap(models)
	if len(out) != 2 {
		t.Fatalf("len = %d, want 2", len(out))
	}

	k3 := out["kimi-k3"].(map[string]any)
	if k3["reasoning"] != true {
		t.Errorf("kimi-k3 reasoning = %v, want true", k3["reasoning"])
	}
	variants, ok := k3["variants"].(map[string]any)
	if !ok {
		t.Fatalf("kimi-k3 variants missing: %+v", k3)
	}
	if len(variants) != 3 {
		t.Errorf("variants = %d, want 3 (low/high/max)", len(variants))
	}
	for _, effort := range []string{"low", "high", "max"} {
		v, ok := variants[effort].(map[string]any)
		if !ok {
			t.Errorf("variant %q missing: %+v", effort, variants)
			continue
		}
		opts := v["options"].(map[string]any)
		if opts["reasoningEffort"] != effort {
			t.Errorf("variant %q reasoningEffort = %v, want %q", effort, opts["reasoningEffort"], effort)
		}
	}

	glm := out["glm-4.5"].(map[string]any)
	if _, ok := glm["reasoning"]; ok {
		t.Error("glm-4.5 (sem efforts) não deve ter 'reasoning'")
	}
	if _, ok := glm["variants"]; ok {
		t.Error("glm-4.5 (sem efforts) não deve ter 'variants'")
	}
}

// TestOpenCodeModelsMap_Empty: entrada vazia → mapa vazio (nunca nil no JSON).
func TestOpenCodeModelsMap_Empty(t *testing.T) {
	out := OpenCodeModelsMap(nil)
	if out == nil || len(out) != 0 {
		t.Errorf("out = %v, want empty non-nil map", out)
	}
}

// TestOpenCodeModelsMapV2: schema OpenCode V2 (ADR-0018) — NENHUM campo V1
// (modalities/reasoning solto/variants-objeto) pode vazar, pois o V2 descarta
// o provider inteiro como malformado. Multimodal ganha capabilities com
// tools+input/output; limit segue sempre completo com os mesmos defaults.
func TestOpenCodeModelsMapV2(t *testing.T) {
	models := []domain.Model{
		{Name: "plain", IsActive: true},
		{Name: "rich", DisplayName: strPtr("Rich Model"), ContextWindow: intPtr(128000),
			OutputLimit: intPtr(4096), Modalities: []string{"text", "image"}, IsActive: true},
		{Name: "off", IsActive: false},
	}

	out := OpenCodeModelsMapV2(models)
	if len(out) != 2 {
		t.Fatalf("len = %d, want 2 (inactive excluded)", len(out))
	}

	plain := out["plain"].(map[string]any)
	if _, ok := plain["capabilities"]; ok {
		t.Error("plain (texto puro, sem efforts) não deve ter capabilities")
	}
	if _, ok := plain["modalities"]; ok {
		t.Error("campo V1 'modalities' não pode aparecer no schema V2")
	}
	limitP := plain["limit"].(map[string]any)
	if limitP["context"] != DefaultContextWindow || limitP["output"] != DefaultOutputLimit {
		t.Errorf("plain limit = %v, want defaults", limitP)
	}

	rich := out["rich"].(map[string]any)
	if rich["name"] != "Rich Model" {
		t.Errorf("rich name = %v, want DisplayName", rich["name"])
	}
	caps, ok := rich["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("rich (multimodal) missing capabilities: %+v", rich)
	}
	if caps["tools"] != true {
		t.Errorf("rich capabilities.tools = %v, want true", caps["tools"])
	}
	input, ok := caps["input"].([]string)
	if !ok || len(input) != 2 || input[0] != "text" || input[1] != "image" {
		t.Errorf("rich capabilities.input = %v, want [text image]", caps["input"])
	}
	output, ok := caps["output"].([]string)
	if !ok || len(output) != 1 || output[0] != "text" {
		t.Errorf("rich capabilities.output = %v, want [text]", caps["output"])
	}
	if _, ok := rich["modalities"]; ok {
		t.Error("campo V1 'modalities' não pode aparecer no schema V2")
	}
}

// TestOpenCodeModelsMapV2_Variants: ReasoningEfforts viram
// capabilities.reasoning.supported + variants ARRAY de {id, settings}
// (no V1 era objeto com options). Ordem dos efforts preservada.
func TestOpenCodeModelsMapV2_Variants(t *testing.T) {
	models := []domain.Model{
		{Name: "kimi-k3", ReasoningEfforts: []string{"low", "high", "max"}, IsActive: true},
		{Name: "glm-4.5", IsActive: true},
	}

	out := OpenCodeModelsMapV2(models)

	k3 := out["kimi-k3"].(map[string]any)
	if _, ok := k3["reasoning"]; ok {
		t.Error("campo V1 'reasoning' solto não pode aparecer no schema V2")
	}
	caps, ok := k3["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("kimi-k3 missing capabilities: %+v", k3)
	}
	reasoning, ok := caps["reasoning"].(map[string]any)
	if !ok || reasoning["supported"] != true {
		t.Errorf("kimi-k3 capabilities.reasoning = %v, want {supported:true}", caps["reasoning"])
	}
	variants, ok := k3["variants"].([]map[string]any)
	if !ok {
		t.Fatalf("kimi-k3 variants deve ser ARRAY (schema V2): %+v", k3["variants"])
	}
	if len(variants) != 3 {
		t.Fatalf("variants = %d, want 3 (low/high/max)", len(variants))
	}
	for i, effort := range []string{"low", "high", "max"} {
		v := variants[i]
		if v["id"] != effort {
			t.Errorf("variants[%d].id = %v, want %q", i, v["id"], effort)
		}
		settings, ok := v["settings"].(map[string]any)
		if !ok || settings["reasoningEffort"] != effort {
			t.Errorf("variants[%d].settings = %v, want {reasoningEffort:%q}", i, v["settings"], effort)
		}
		if _, ok := v["options"]; ok {
			t.Error("campo V1 'options' não pode aparecer na variant V2 (usar settings)")
		}
	}

	glm := out["glm-4.5"].(map[string]any)
	if _, ok := glm["variants"]; ok {
		t.Error("glm-4.5 (sem efforts) não deve ter 'variants'")
	}
	if _, ok := glm["capabilities"]; ok {
		t.Error("glm-4.5 (sem efforts, texto puro) não deve ter 'capabilities'")
	}
}

// TestOpenCodeModelsMapV2_Empty: entrada vazia → mapa vazio (nunca nil).
func TestOpenCodeModelsMapV2_Empty(t *testing.T) {
	out := OpenCodeModelsMapV2(nil)
	if out == nil || len(out) != 0 {
		t.Errorf("out = %v, want empty non-nil map", out)
	}
}

// TestOpenAIList: formato OpenAI — data é sempre array (nunca null).
func TestOpenAIList(t *testing.T) {
	entries := []Entry{{Name: "m1", ProviderSlug: "deepseek", CreatedUnix: 1700000000}}
	out := OpenAIList(entries)
	if out["object"] != "list" {
		t.Errorf("object = %v, want list", out["object"])
	}
	data := out["data"].([]map[string]any)
	if len(data) != 1 {
		t.Fatalf("len(data) = %d, want 1", len(data))
	}
	e := data[0]
	if e["id"] != "m1" || e["object"] != "model" || e["owned_by"] != "deepseek" || e["created"] != int64(1700000000) {
		t.Errorf("entry = %v", e)
	}

	empty := OpenAIList(nil)
	if d := empty["data"].([]map[string]any); d == nil || len(d) != 0 {
		t.Errorf("empty data = %v, want empty non-nil slice", d)
	}
}
