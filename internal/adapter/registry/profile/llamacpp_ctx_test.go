package profile

import (
	"testing"
)

// The payload is the live shape from a llama.cpp server (pegasus), which reports
// the context window in meta rather than as vLLM's max_model_len.
const llamaCppPayload = `{
  "models": [{"name": "ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M", "model": "ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M"}],
  "object": "list",
  "data": [{
    "id": "ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M",
    "aliases": ["ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M"],
    "object": "model",
    "owned_by": "llamacpp",
    "meta": {"n_vocab": 248320, "n_ctx": 262144, "n_ctx_train": 262144, "n_embd": 5120},
    "created": 1794343247
  }]
}`

func TestLlamaCppParserReadsContextWindow(t *testing.T) {
	models, err := (&llamaCppParser{}).Parse([]byte(llamaCppPayload))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("models = %d, want 1", len(models))
	}
	m := models[0]
	if m.Name != "ukisai/Swift-1.5-Qwen3.8-27B-GGUF:Q4_K_M" {
		t.Errorf("name = %q", m.Name)
	}
	if m.Details == nil || m.Details.MaxContextLength == nil {
		t.Fatal("context length was not extracted from meta")
	}
	if got := *m.Details.MaxContextLength; got != 262144 {
		t.Errorf("MaxContextLength = %d, want 262144", got)
	}
}

func TestLlamaCppParserFallsBackToTrainingWindow(t *testing.T) {
	// Older builds emit only n_ctx_train.
	payload := `{"data":[{"id":"m","meta":{"n_ctx_train":8192}}]}`
	models, err := (&llamaCppParser{}).Parse([]byte(payload))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if models[0].Details == nil || models[0].Details.MaxContextLength == nil {
		t.Fatal("context length was not extracted from n_ctx_train")
	}
	if got := *models[0].Details.MaxContextLength; got != 8192 {
		t.Errorf("MaxContextLength = %d, want 8192", got)
	}
}

func TestLlamaCppParserWithoutMeta(t *testing.T) {
	// No meta at all: no context length, and no panic.
	payload := `{"data":[{"id":"m"}]}`
	models, err := (&llamaCppParser{}).Parse([]byte(payload))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if models[0].Details != nil && models[0].Details.MaxContextLength != nil {
		t.Errorf("context length = %d, want none", *models[0].Details.MaxContextLength)
	}
}
