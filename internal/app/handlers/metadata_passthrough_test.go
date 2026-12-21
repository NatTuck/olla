package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/core/domain"
)

// The catalogue endpoints surface declared modalities/thinking levels and the
// preserved upstream metadata, both in the listing (unified + OpenAI formats)
// and on the detail response.
func TestUnifiedModels_ExposeDeclaredMetadata(t *testing.T) {
	t.Parallel()

	styled := &mockStyledLogger{}
	profileFactory, err := profile.NewFactory("../../../config/profiles")
	require.NoError(t, err)
	prof, err := profileFactory.GetProfile(domain.ProfileVLLM)
	require.NoError(t, err)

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
		"output_modalities":["text"]
	}]}`
	models, err := prof.ParseModelsResponse([]byte(body))
	require.NoError(t, err)

	u, uerr := url.Parse("http://typhon:8002")
	require.NoError(t, uerr)
	ep := &domain.Endpoint{Name: "typhon-8002", URL: u, URLString: u.String(), Type: domain.ProfileVLLM, Status: domain.StatusHealthy}

	reg := registry.NewUnifiedMemoryModelRegistry(styled, nil, nil, nil)
	ctx := t.Context()
	reg.RegisterEndpoint(ep)
	require.NoError(t, reg.RegisterModelsWithEndpoint(ctx, ep, models))
	require.Eventually(t, func() bool {
		all, gerr := reg.GetUnifiedModels(ctx)
		return gerr == nil && len(all) == 1
	}, 5e9, 1e7, "async unification did not complete")

	app := &Application{
		modelRegistry:    reg,
		repository:       &mockRepository{endpoints: []*domain.Endpoint{ep}},
		converterFactory: converter.NewConverterFactory(),
		logger:           styled,
	}

	t.Run("unified listing", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.unifiedModelsHandler(w, httptest.NewRequest(http.MethodGet, "/olla/models?include_unavailable=true", nil))
		require.Equal(t, http.StatusOK, w.Code)

		var resp converter.UnifiedModelResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 1)
		d := resp.Data[0]
		assert.Equal(t, []string{"text", "image"}, d.InputModalities)
		assert.Equal(t, []string{"text"}, d.OutputModalities)
		assert.Equal(t, []string{"low", "high", "max"}, d.ThinkingLevels)
		require.NotNil(t, d.Olla)
		assert.Equal(t, []string{"text", "image"}, d.Olla.InputModalities)
		assert.Contains(t, d.Olla.Metadata, "upstream")
	})

	t.Run("openai listing", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.unifiedModelsHandler(w, httptest.NewRequest(http.MethodGet, "/olla/models?format=openai", nil))
		require.Equal(t, http.StatusOK, w.Code)

		var resp converter.OpenAIModelResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []string{"text", "image"}, resp.Data[0].InputModalities)
		assert.Equal(t, []string{"low", "high", "max"}, resp.Data[0].ThinkingLevels)
	})

	t.Run("detail", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.unifiedModelByAliasHandler(w, httptest.NewRequest(http.MethodGet, "/olla/models/deepseek-ai/deepseek-flash", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var summary UnifiedModelSummary
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &summary))
		assert.Equal(t, []string{"text", "image"}, summary.InputModalities)
		assert.Equal(t, []string{"text"}, summary.OutputModalities)
		assert.Equal(t, []string{"low", "high", "max"}, summary.ThinkingLevels)
		assert.Contains(t, summary.Metadata, "upstream")
	})
}
