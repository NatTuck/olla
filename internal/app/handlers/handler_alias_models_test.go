package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

func aliasTestEndpoint(t *testing.T, name, rawURL, endpointType string, status domain.EndpointStatus) *domain.Endpoint {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	return &domain.Endpoint{
		Name:      name,
		URL:       parsed,
		URLString: parsed.String(),
		Type:      endpointType,
		Status:    status,
	}
}

// aliasFixture builds a unified registry with one Ollama backend serving
// llama3.1:8b and one vLLM backend (named typhon-8002) serving qwen3-8b, plus
// one alias for each: an explicit endpoint-scoped alias and a plain one.
func aliasFixture(t *testing.T) (*Application, []*domain.Endpoint) {
	t.Helper()
	styled := &mockStyledLogger{}

	ollamaEP := aliasTestEndpoint(t, "ollama-1", "http://ollama:11434", domain.ProfileOllama, domain.StatusHealthy)
	vllmEP := aliasTestEndpoint(t, "typhon-8002", "http://typhon:8002", domain.ProfileVLLM, domain.StatusHealthy)
	endpoints := []*domain.Endpoint{ollamaEP, vllmEP}

	reg := registry.NewUnifiedMemoryModelRegistry(styled, nil, nil, nil)
	ctx := context.Background()
	reg.RegisterEndpoint(ollamaEP)
	reg.RegisterEndpoint(vllmEP)

	family := "llama"
	maxCtx := int64(4096)
	require.NoError(t, reg.RegisterModelsWithEndpoint(ctx, ollamaEP, []*domain.ModelInfo{
		{Name: "llama3.1:8b", Details: &domain.ModelDetails{Family: &family}},
	}))
	require.NoError(t, reg.RegisterModelsWithEndpoint(ctx, vllmEP, []*domain.ModelInfo{
		{Name: "qwen3-8b", Details: &domain.ModelDetails{MaxContextLength: &maxCtx}},
	}))
	require.Eventually(t, func() bool {
		models, err := reg.GetUnifiedModels(ctx)
		return err == nil && len(models) >= 2
	}, 5*time.Second, 10*time.Millisecond, "async unification did not complete")

	aliasResolver := registry.NewAliasResolverWithEndpoints(map[string][]string{
		"fast-flash": {"typhon-8002/qwen3-8b"},
		"fast-llama": {"llama3.1:8b"},
	}, []string{"typhon-8002"}, styled)

	return &Application{
		modelRegistry:    reg,
		repository:       &mockRepository{endpoints: endpoints},
		converterFactory: converter.NewConverterFactory(),
		aliasResolver:    aliasResolver,
		logger:           styled,
	}, endpoints
}

func TestWithAliases_EndpointScopedEntry(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)

	models := app.withAliases(context.Background(), nil, "")
	require.Len(t, models, 2)

	byID := make(map[string]*domain.UnifiedModel, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}

	entry := byID["fast-flash"]
	require.NotNil(t, entry, "endpoint-scoped alias should be listed")
	assert.True(t, entry.IsAlias)
	require.Len(t, entry.SourceEndpoints, 1)
	assert.Equal(t, "typhon-8002", entry.SourceEndpoints[0].EndpointName)
	assert.Equal(t, "qwen3-8b", entry.SourceEndpoints[0].NativeName)
	require.NotNil(t, entry.MaxContextLength)
	assert.Equal(t, int64(4096), *entry.MaxContextLength, "context length comes from the target model")

	plain := byID["fast-llama"]
	require.NotNil(t, plain, "plain alias should be listed")
	assert.True(t, plain.IsAlias)
	require.Len(t, plain.SourceEndpoints, 1)
	assert.Equal(t, "ollama-1", plain.SourceEndpoints[0].EndpointName)
	assert.Equal(t, "llama3.1:8b", plain.SourceEndpoints[0].NativeName)
}

func TestWithAliases_ProviderScope(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)
	ctx := context.Background()

	ids := func(models []*domain.UnifiedModel) []string {
		out := make([]string, 0, len(models))
		for _, model := range models {
			out = append(out, model.ID)
		}
		return out
	}

	// The vLLM-scoped listing can reach the endpoint-pinned alias but not the
	// Ollama-only one.
	vllmModels := app.withAliases(ctx, nil, "vllm")
	assert.Equal(t, []string{"fast-flash"}, ids(vllmModels))

	ollamaModels := app.withAliases(ctx, nil, "ollama")
	assert.Equal(t, []string{"fast-llama"}, ids(ollamaModels))
}

func TestWithAliases_DoesNotDuplicateRealModelIDs(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)

	// A real model already emitting the alias name wins; the listing must not
	// carry two entries with the same id.
	existing := []*domain.UnifiedModel{{ID: "fast-flash"}}
	models := app.withAliases(context.Background(), existing, "")

	count := 0
	for _, model := range models {
		if emittedModelID(model) == "fast-flash" {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

func TestUnifiedModelsHandler_IncludesAliases(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)

	w := httptest.NewRecorder()
	app.unifiedModelsHandler(w, httptest.NewRequest(http.MethodGet, "/olla/models?format=openai", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var response converter.OpenAIModelResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

	byID := make(map[string]converter.OpenAIModelData, len(response.Data))
	for _, model := range response.Data {
		byID[model.ID] = model
	}

	require.Contains(t, byID, "fast-flash")
	assert.True(t, byID["fast-flash"].Alias, "the entry is marked as an alias")
	require.Contains(t, byID, "fast-llama")
	assert.True(t, byID["fast-llama"].Alias)

	// The discovered models are still listed and are not marked as aliases.
	require.NotEmpty(t, byID, "discovered models should still be listed")
	for id, model := range byID {
		if id == "fast-flash" || id == "fast-llama" {
			continue
		}
		assert.False(t, model.Alias, "%s is a discovered model", id)
	}
}

func TestUnifiedModelsHandler_AliasMarkerInUnifiedFormat(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)

	w := httptest.NewRecorder()
	app.unifiedModelsHandler(w, httptest.NewRequest(http.MethodGet, "/olla/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var response converter.UnifiedModelResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

	var found bool
	for _, model := range response.Data {
		if model.ID == "fast-flash" {
			found = true
			assert.True(t, model.Alias)
			require.NotNil(t, model.Olla)
			require.Len(t, model.Olla.Availability, 1)
			assert.Equal(t, "typhon-8002", model.Olla.Availability[0].Endpoint)
			assert.NotEmpty(t, model.Olla.Availability[0].State)
		}
	}
	assert.True(t, found, "alias entry missing from the unified listing")
}

func TestUnifiedModelByAliasHandler_ConfiguredAlias(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)

	// The handler is registered on the /olla/models/ subtree; call it directly
	// with the path the mux would pass through.
	req := httptest.NewRequest(http.MethodGet, "/olla/models/fast-flash", nil)
	w := httptest.NewRecorder()
	app.unifiedModelByAliasHandler(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var summary UnifiedModelSummary
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &summary))
	assert.Equal(t, "fast-flash", summary.ID)
	assert.Equal(t, []string{"typhon-8002"}, summary.Endpoints)
}

func TestGetProviderModels_IncludesAliasesInScope(t *testing.T) {
	t.Parallel()
	app, _ := aliasFixture(t)
	ctx := context.Background()

	vllmModels, err := app.getProviderModels(ctx, "vllm")
	require.NoError(t, err)
	vllmIDs := make(map[string]bool, len(vllmModels))
	for _, model := range vllmModels {
		vllmIDs[model.ID] = true
	}
	assert.True(t, vllmIDs["fast-flash"], "the pinned alias belongs to the vLLM listing")
	assert.False(t, vllmIDs["fast-llama"], "the Ollama-only alias must not leak into the vLLM listing")

	ollamaModels, err := app.getProviderModels(ctx, "ollama")
	require.NoError(t, err)
	ollamaIDs := make(map[string]bool, len(ollamaModels))
	for _, model := range ollamaModels {
		ollamaIDs[model.ID] = true
	}
	assert.True(t, ollamaIDs["fast-llama"])
	assert.False(t, ollamaIDs["fast-flash"])
}

func TestResolveAliasEndpoints_EndpointScopedRoutesToNamedEndpoint(t *testing.T) {
	t.Parallel()
	styled := &mockStyledLogger{}

	typhon := aliasTestEndpoint(t, "typhon-8002", "http://typhon:8002", domain.ProfileVLLM, domain.StatusHealthy)
	other := aliasTestEndpoint(t, "other-8002", "http://other:8002", domain.ProfileVLLM, domain.StatusHealthy)

	// The model exists on both backends; only the named one may be selected.
	modelRegistry := &mockSimpleModelRegistry{endpointsForModel: map[string][]string{
		"fast-flash": {"http://typhon:8002", "http://other:8002"},
	}}
	aliasResolver := registry.NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"}, styled)

	app := &Application{modelRegistry: modelRegistry, aliasResolver: aliasResolver, logger: styled}
	profile := domain.NewRequestProfile("/v1/chat/completions")
	profile.ModelName = "fast-flash"

	result := app.resolveAliasEndpoints(context.Background(), profile, []*domain.Endpoint{typhon, other}, styled)

	require.Len(t, result, 1)
	assert.Equal(t, "typhon-8002", result[0].Name)

	rawMap, ok := profile.InspectionMeta.Load(constants.ContextModelAliasMapKey)
	require.True(t, ok)
	aliasMap, ok := rawMap.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "fast-flash", aliasMap["http://typhon:8002"])
}

func TestResolveAliasEndpoints_EndpointScopedFailsClosed(t *testing.T) {
	t.Parallel()
	styled := &mockStyledLogger{}

	other := aliasTestEndpoint(t, "other-8002", "http://other:8002", domain.ProfileVLLM, domain.StatusHealthy)

	// The named backend is not a candidate (down, or out of the route's provider
	// scope). Explicit routing must not fall back to a different backend.
	modelRegistry := &mockSimpleModelRegistry{
		endpointsForModel: map[string][]string{"fast-flash": {"http://other:8002"}},
		strict:            true,
	}
	aliasResolver := registry.NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"}, styled)

	app := &Application{modelRegistry: modelRegistry, aliasResolver: aliasResolver, logger: styled}
	profile := domain.NewRequestProfile("/v1/chat/completions")
	profile.ModelName = "fast-flash"

	result := app.resolveAliasEndpoints(context.Background(), profile, []*domain.Endpoint{other}, styled)

	assert.Empty(t, result, "an unavailable pinned endpoint must not fall back elsewhere")
	require.NotNil(t, profile.RoutingDecision)
	assert.Equal(t, http.StatusServiceUnavailable, profile.RoutingDecision.StatusCode)
	assert.Equal(t, "alias", profile.RoutingDecision.Strategy)
}
