package unifier

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/thushan/olla/internal/core/domain"
)

// Declared upstream capabilities outrank name heuristics: a model whose name
// lacks "vision"/"reasoning" still advertises and routes by what the backend
// reported.
func TestInferCapabilitiesFromDeclaredUpstream(t *testing.T) {
	t.Run("vLLM declares vision, tools, reasoning", func(t *testing.T) {
		metadata := map[string]interface{}{
			"upstream": map[string]any{
				"supports_vision":           true,
				"supports_function_calling": true,
				"supports_reasoning":        true,
			},
		}
		caps := inferCapabilitiesFromMetadata("", "acme/model-with-boring-name", 0, metadata)
		assert.Contains(t, caps, "vision")
		assert.Contains(t, caps, "multimodal")
		assert.Contains(t, caps, "image-understanding")
		assert.Contains(t, caps, "function_calling")
		assert.Contains(t, caps, "reasoning")
	})

	t.Run("llama.cpp capabilities and nested modalities", func(t *testing.T) {
		metadata := map[string]interface{}{
			"upstream": map[string]any{
				"capabilities": []any{"completion", "multimodal"},
				"architecture": map[string]any{
					"input_modalities": []any{"text", "image", "video"},
				},
			},
		}
		caps := inferCapabilitiesFromMetadata("", "unsloth/Qwen4-35B-A3B-GGUF", 0, metadata)
		assert.Contains(t, caps, "vision")
		assert.Contains(t, caps, "multimodal")
		assert.Contains(t, caps, "image-understanding")
	})

	t.Run("flat modalities imply vision", func(t *testing.T) {
		metadata := map[string]interface{}{
			"upstream": map[string]any{
				"input_modalities": []any{"text", "image"},
			},
		}
		caps := inferCapabilitiesFromMetadata("", "deepseek-ai/deepseek-flash", 0, metadata)
		assert.Contains(t, caps, "vision")
	})

	t.Run("text-only modalities do not claim vision", func(t *testing.T) {
		metadata := map[string]interface{}{
			"upstream": map[string]any{
				"input_modalities": []any{"text"},
			},
		}
		caps := inferCapabilitiesFromMetadata("", "acme/plain-7b", 0, metadata)
		assert.NotContains(t, caps, "vision")
		assert.NotContains(t, caps, "multimodal")
	})
}

// InputModalities/OutputModalities/ThinkingLevels read both flat and nested
// shapes from preserved upstream objects.
func TestDomainModalitiesFromUpstream(t *testing.T) {
	upstream := map[string]any{
		"input_modalities":  []any{"text", "image"},
		"output_modalities": []any{"text"},
		"thinking_levels":   []any{"low", "high"},
	}
	wrapped := map[string]any{"upstream": upstream}

	assert.Equal(t, []string{"text", "image"}, domain.InputModalities(wrapped))
	assert.Equal(t, []string{"text"}, domain.OutputModalities(wrapped))
	assert.Equal(t, []string{"low", "high"}, domain.ThinkingLevels(wrapped))
	assert.True(t, domain.DeclaredVision(wrapped))
}

// "multimodal" alone is not vision: llama.cpp sets it for any projector,
// including audio-only ones. Only image/video modalities or an explicit vision
// flag count.
func TestDeclaredVision_RejectsAudioOnlyMultimodal(t *testing.T) {
	audio := map[string]any{"upstream": map[string]any{
		"capabilities":     []any{"completion", "multimodal"},
		"input_modalities": []any{"text", "audio"},
	}}
	assert.False(t, domain.DeclaredVision(audio))

	image := map[string]any{"upstream": map[string]any{
		"input_modalities": []any{"text", "image"},
	}}
	assert.True(t, domain.DeclaredVision(image))
}

// Declared upstream capabilities are mapped into Olla's vocabulary rather than
// copied verbatim, so a backend's private strings do not leak into the catalogue.
func TestInferCapabilities_MapsUpstreamVocabulary(t *testing.T) {
	metadata := map[string]interface{}{
		"upstream": map[string]any{
			"capabilities": []any{"completion", "multimodal", "tools", "private-backend-tag"},
		},
	}
	caps := inferCapabilitiesFromMetadata("", "acme/plain-7b", 0, metadata)
	assert.Contains(t, caps, "completion")
	assert.Contains(t, caps, "function_calling")
	assert.NotContains(t, caps, "tools", "backend vocabulary must not leak verbatim")
	assert.NotContains(t, caps, "private-backend-tag")
}

// A backend that declares output modalities without text (TTS-only, decision
// model) is not advertised as a text generator.
func TestInferCapabilities_NonTextOutputDropsTextGeneration(t *testing.T) {
	metadata := map[string]interface{}{
		"upstream": map[string]any{
			"output_modalities": []any{"audio"},
		},
	}
	caps := inferCapabilitiesFromMetadata("", "acme/tts-1", 0, metadata)
	assert.NotContains(t, caps, "text-generation")
	assert.NotContains(t, caps, "chat")
}

// SanitizedMetadata strips Olla's internal bookkeeping keys and the upstream
// fields that can carry host paths or credentials.
func TestSanitizedMetadata_RedactsSensitiveUpstreamFields(t *testing.T) {
	metadata := map[string]any{
		"platforms":           map[string]bool{"vllm": true},
		"last_seen":           "2026-12-20T00:00:00Z",
		"metadata_confidence": 0.9,
		"upstream": map[string]any{
			"id":               "acme/model",
			"supports_vision":  true,
			"root":             "/ckpt/snapshots/abc",
			"permission":       []any{map[string]any{"id": "perm-1"}},
			"status":           map[string]any{"args": []any{"--api-key", "secret"}},
			"path":             "/models/foo.gguf",
			"preset":           "default",
			"input_modalities": []any{"text", "image"},
		},
	}
	out := domain.SanitizedMetadata(metadata)
	assert.NotContains(t, out, "platforms")
	assert.NotContains(t, out, "last_seen")
	assert.NotContains(t, out, "metadata_confidence")

	up, ok := out["upstream"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, "acme/model", up["id"])
	assert.Equal(t, true, up["supports_vision"])
	assert.NotContains(t, up, "root")
	assert.NotContains(t, up, "permission")
	assert.NotContains(t, up, "status")
	assert.NotContains(t, up, "path")
	assert.NotContains(t, up, "preset")
}
