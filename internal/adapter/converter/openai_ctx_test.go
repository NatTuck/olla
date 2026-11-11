package converter

import (
	"encoding/json"
	"testing"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

func TestOpenAIConverterEmitsMaxModelLen(t *testing.T) {
	ctx := int64(262144)
	models := []*domain.UnifiedModel{
		{
			ID:               "realderpz/Swift-1.5-Qwen3.8-27B-FP8",
			Aliases:          []domain.AliasEntry{{Name: "realderpz/Swift-1.5-Qwen3.8-27B-FP8", Source: "vllm"}},
			MaxContextLength: &ctx,
		},
		{
			ID: "no-context",
		},
	}

	out, err := NewOpenAIConverter().ConvertToFormat(models, ports.ModelFilters{})
	if err != nil {
		t.Fatalf("ConvertToFormat: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen *int64 `json:"max_model_len"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.Data) != 2 {
		t.Fatalf("data = %d, want 2", len(decoded.Data))
	}
	if decoded.Data[0].MaxModelLen == nil || *decoded.Data[0].MaxModelLen != 262144 {
		t.Errorf("max_model_len = %v, want 262144", decoded.Data[0].MaxModelLen)
	}
	if decoded.Data[1].MaxModelLen != nil {
		t.Errorf("a model without a context length must omit max_model_len, got %v", *decoded.Data[1].MaxModelLen)
	}
}
