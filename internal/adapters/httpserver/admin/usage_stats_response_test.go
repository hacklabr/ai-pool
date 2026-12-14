package admin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestUsageStatsDataResponse_ErrorsEnvelope valida o contrato JSON do campo
// `errors` do payload de estatísticas (issue #44): omitido quando nenhum
// breakdown falhou; presente como mapa dimensão → mensagem fixa quando falhou.
// O texto do erro de infra NUNCA entra no payload.
func TestUsageStatsDataResponse_ErrorsEnvelope(t *testing.T) {
	base := usageStatsDataResponse{
		From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Bucket: "day",
		Series: []usageStatsPointJSON{},
	}

	// Sem erros → campo omitido (omitempty, mapa nil).
	b, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal sem erros: %v", err)
	}
	if strings.Contains(string(b), `"errors"`) {
		t.Errorf("sem erros o campo `errors` deveria ser omitido: %s", b)
	}
	if !strings.Contains(string(b), `"series":[]`) {
		t.Errorf("series deveria serializar como lista vazia: %s", b)
	}

	// Com erro em uma dimensão → mapa com a mensagem fixa.
	withErr := base
	withErr.Errors = map[string]string{"model": "could not load breakdown"}
	b, err = json.Marshal(withErr)
	if err != nil {
		t.Fatalf("marshal com erros: %v", err)
	}
	var got struct {
		Errors map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Errors) != 1 || got.Errors["model"] != "could not load breakdown" {
		t.Errorf("errors = %v, want {model: could not load breakdown}", got.Errors)
	}
}
