package converter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

func TestConverters_ExposeDeclaredModalitiesAndMetadata(t *testing.T) {
	upstream := map[string]any{
		"input_modalities":  []any{"text", "image"},
		"output_modalities": []any{"text"},
		"thinking_levels":   []any{"low", "high"},
		"supports_vision":   true,
	}
	model := &domain.UnifiedModel{
		ID: "acme/model",
		Metadata: map[string]interface{}{
			"upstream":  upstream,
			"platforms": map[string]bool{"vllm": true},
		},
		Aliases: []domain.AliasEntry{{Name: "acme/model", Source: "vllm"}},
	}

	t.Run("unified", func(t *testing.T) {
		res, err := NewUnifiedConverter().ConvertToFormat([]*domain.UnifiedModel{model}, ports.ModelFilters{})
		require.NoError(t, err)
		resp := res.(UnifiedModelResponse)
		require.Len(t, resp.Data, 1)
		d := resp.Data[0]

		assert.Equal(t, []string{"text", "image"}, d.InputModalities)
		assert.Equal(t, []string{"text"}, d.OutputModalities)
		assert.Equal(t, []string{"low", "high"}, d.ThinkingLevels)

		require.NotNil(t, d.Olla)
		assert.Equal(t, []string{"text", "image"}, d.Olla.InputModalities)
		assert.Equal(t, []string{"text"}, d.Olla.OutputModalities)
		assert.Equal(t, []string{"low", "high"}, d.Olla.ThinkingLevels)

		// upstream object is preserved, unifier bookkeeping is stripped
		require.NotNil(t, d.Olla.Metadata)
		assert.Contains(t, d.Olla.Metadata, "upstream")
		assert.NotContains(t, d.Olla.Metadata, "platforms")
	})

	t.Run("openai", func(t *testing.T) {
		res, err := NewOpenAIConverter().ConvertToFormat([]*domain.UnifiedModel{model}, ports.ModelFilters{})
		require.NoError(t, err)
		resp := res.(OpenAIModelResponse)
		require.Len(t, resp.Data, 1)
		d := resp.Data[0]

		assert.Equal(t, []string{"text", "image"}, d.InputModalities)
		assert.Equal(t, []string{"low", "high"}, d.ThinkingLevels)
	})
}
