package profile

import (
	"fmt"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

type llamaCppParser struct{}

// Parse transforms llama.cpp /v1/models response into unified ModelInfo structures
// llama.cpp serves GGUF models exclusively and uses OpenAI-compatible format
func (p *llamaCppParser) Parse(data []byte) ([]*domain.ModelInfo, error) {
	if len(data) == 0 {
		// looks like there's no models available
		return make([]*domain.ModelInfo, 0), nil
	}

	// Decode only fields discovery uses. Upstream metadata types can change
	// independently, and the duplicate Ollama-compatible models array is unused.
	var response struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
			Created int64  `json:"created"`
			// llama.cpp reports the context window in meta, not as the vLLM-style
			// max_model_len. Decoded as raw bytes and read with gjson because
			// upstream metadata types change independently (and can be absent,
			// null, a string, or a bool): a typed struct would make one odd
			// field fail the whole model list.
			Meta jsoniter.RawMessage `json:"meta"`
		} `json:"data"`
	}
	const LlamaCpp = "llamacpp"

	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("failed to parse llama.cpp response: %w", err)
	}

	models := make([]*domain.ModelInfo, 0, len(response.Data))
	rawModels := rawModelObjects(data, "data", "id")
	now := time.Now()

	for _, model := range response.Data {
		// SCOUT-86: Failure when llamacpp has no models
		if model.ID == "" {
			continue
		}

		modelInfo := &domain.ModelInfo{
			Name:     model.ID,
			LastSeen: now,
			Metadata: rawModels[model.ID],
		}

		// llama.cpp provides OpenAI-compatible metadata
		details := &domain.ModelDetails{}

		// Set creation time if available
		if model.Created > 0 {
			createdTime := time.Unix(model.Created, 0)
			details.ModifiedAt = &createdTime
		}

		// Context window: prefer the configured window (n_ctx) over the training
		// window (n_ctx_train), which older builds may be the only source of.
		if len(model.Meta) > 0 {
			meta := gjson.ParseBytes(model.Meta)
			ctx := meta.Get("n_ctx").Int()
			if ctx <= 0 {
				ctx = meta.Get("n_ctx_train").Int()
			}
			if ctx > 0 {
				length := ctx
				details.MaxContextLength = &length
			}
		}

		// Extract publisher from OwnedBy field
		// Skip "llamacpp" as it's the default value, not an actual publisher
		if model.OwnedBy != "" && model.OwnedBy != LlamaCpp {
			details.Publisher = &model.OwnedBy
		}

		// llama.cpp exclusively serves GGUF format
		// This is a defining architectural characteristic
		format := constants.RecipeGGUF
		details.Format = &format
		modelInfo.Details = details

		models = append(models, modelInfo)
	}

	return models, nil
}
