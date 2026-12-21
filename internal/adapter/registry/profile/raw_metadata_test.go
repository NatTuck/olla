package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Discovery parsers preserve the complete upstream model object so metadata
// the typed structs do not model (modalities, declared capabilities, new
// fields) survives to the unifier and the catalogue API.
func TestParsersPreserveRawUpstreamMetadata(t *testing.T) {
	t.Parallel()

	t.Run("vLLM", func(t *testing.T) {
		t.Parallel()
		body := `{"object":"list","data":[{
			"id":"deepseek-ai/deepseek-flash",
			"object":"model",
			"owned_by":"resin",
			"max_model_len":512000,
			"supports_vision":true,
			"supports_function_calling":true,
			"supports_reasoning":true,
			"thinking_levels":["low","high","max"],
			"input_modalities":["text","image"],
			"output_modalities":["text"],
			"custom_future_field":{"nested":1}
		}]}`

		models, err := (&vllmParser{}).Parse([]byte(body))
		require.NoError(t, err)
		require.Len(t, models, 1)

		raw := models[0].Metadata
		require.NotNil(t, raw)
		assert.Equal(t, true, raw["supports_vision"])
		assert.Equal(t, true, raw["supports_function_calling"])
		assert.Equal(t, true, raw["supports_reasoning"])
		assert.Equal(t, []any{"low", "high", "max"}, raw["thinking_levels"])
		assert.Equal(t, []any{"text", "image"}, raw["input_modalities"])
		assert.Equal(t, []any{"text"}, raw["output_modalities"])
		assert.Equal(t, map[string]any{"nested": float64(1)}, raw["custom_future_field"])
	})

	t.Run("llama.cpp", func(t *testing.T) {
		t.Parallel()
		body := `{"object":"list","data":[{
			"id":"unsloth/Qwen4-35B-A3B-GGUF:UD-Q8_K_XL",
			"object":"model",
			"owned_by":"llamacpp",
			"capabilities":["completion","multimodal"],
			"architecture":{
				"input_modalities":["text","image","video"],
				"output_modalities":["text"]
			},
			"meta":{"n_ctx":1048576,"n_ctx_train":1048576}
		}]}`

		models, err := (&llamaCppParser{}).Parse([]byte(body))
		require.NoError(t, err)
		require.Len(t, models, 1)

		raw := models[0].Metadata
		require.NotNil(t, raw)
		assert.Equal(t, []any{"completion", "multimodal"}, raw["capabilities"])
		arch, ok := raw["architecture"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, []any{"text", "image", "video"}, arch["input_modalities"])
		assert.Equal(t, []any{"text"}, arch["output_modalities"])
	})

	t.Run("OpenAI-compatible", func(t *testing.T) {
		t.Parallel()
		body := `{"object":"list","data":[{
			"id":"acme/chatty-7b",
			"object":"model",
			"owned_by":"acme",
			"supports_vision":true,
			"input_modalities":["text","image"]
		}]}`

		models, err := (&openAIParser{}).Parse([]byte(body))
		require.NoError(t, err)
		require.Len(t, models, 1)

		raw := models[0].Metadata
		require.NotNil(t, raw)
		assert.Equal(t, true, raw["supports_vision"])
		assert.Equal(t, []any{"text", "image"}, raw["input_modalities"])
	})

	t.Run("TEI /info", func(t *testing.T) {
		t.Parallel()
		body := `{"model_id":"/data/embed","served_model_name":"acme/embed","max_input_length":8192,"custom_future_field":true}`
		models, err := (&textEmbeddingInferenceParser{}).Parse([]byte(body))
		require.NoError(t, err)
		require.Len(t, models, 1)

		raw := models[0].Metadata
		require.NotNil(t, raw)
		assert.Equal(t, true, raw["custom_future_field"])
		assert.Equal(t, float64(8192), raw["max_input_length"])
	})
}
