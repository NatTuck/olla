package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/constants"

	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/pkg/format"
)

// ModelAvailability represents the availability status of a model
type ModelAvailability struct {
	Status             string   `json:"status"`              // "available", "unavailable", "partial"
	HealthyEndpoints   []string `json:"healthy_endpoints"`   // Endpoint names where model is available
	UnhealthyEndpoints []string `json:"unhealthy_endpoints"` // Endpoint names where model exists but endpoint is unhealthy
	TotalEndpoints     int      `json:"total_endpoints"`     // Total number of endpoints with this model
	HealthyCount       int      `json:"healthy_count"`       // Number of healthy endpoints
}

// UnifiedModelSummary represents a unified model in the API response
type UnifiedModelSummary struct {
	MaxContextLength *int64             `json:"max_context_length,omitempty"`
	Availability     *ModelAvailability `json:"availability,omitempty"` // Only included when include_unavailable=true
	ID               string             `json:"id"`                     // Canonical ID
	Alias            bool               `json:"alias,omitempty"`        // True for a configured model alias
	Family           string             `json:"family"`
	Variant          string             `json:"variant"`
	Type             string             `json:"type,omitempty"` // llm, vlm, embeddings, reranker, classifier
	ParameterSize    string             `json:"parameter_size"`
	Quantization     string             `json:"quantization"`
	Format           string             `json:"format"`
	TotalDiskSize    string             `json:"total_disk_size"`
	LastSeen         string             `json:"last_seen"`
	Aliases          []string           `json:"aliases"`
	Endpoints        []string           `json:"endpoints"`        // Endpoint names only
	LoadedEndpoints  []string           `json:"loaded_endpoints"` // Where model is loaded (names only)
	Capabilities     []string           `json:"capabilities"`
	// Declared upstream modalities and reasoning levels, preserved so clients
	// can see capabilities the backend advertised without re-probing.
	InputModalities  []string       `json:"input_modalities,omitempty"`
	OutputModalities []string       `json:"output_modalities,omitempty"`
	ThinkingLevels   []string       `json:"thinking_levels,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	ParameterCount   int64          `json:"parameter_count"`
}

// UnifiedModelResponse represents the full unified models API response
type UnifiedModelResponse struct {
	Timestamp        time.Time                `json:"timestamp"`
	ModelsByFamily   map[string][]string      `json:"models_by_family"`
	UnificationStats *domain.UnificationStats `json:"unification_stats,omitempty"`
	UnifiedModels    []UnifiedModelSummary    `json:"unified_models"`
	TotalModels      int                      `json:"total_models"`
	TotalFamilies    int                      `json:"total_families"`
	TotalEndpoints   int                      `json:"total_endpoints"`
}

// unifiedModelsHandler returns unified model information
func (a *Application) unifiedModelsHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qry := r.URL.Query()

	// Check if registry supports unified models
	unifiedRegistry, ok := a.modelRegistry.(*registry.UnifiedMemoryModelRegistry)
	if !ok {
		// Fall back to regular models handler
		a.modelsStatusHandler(w, r)
		return
	}

	// Parse query parameters
	format := qry.Get("format")
	if format == "" {
		format = "unified" // Default format
	}

	// Parse query parameters
	filters, includeUnavailable, err := a.parseUnifiedModelsQuery(qry)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Get all unified models
	unifiedModels, err := unifiedRegistry.GetUnifiedModels(ctx)
	if err != nil {
		http.Error(w, "Failed to get unified models", http.StatusInternalServerError)
		return
	}

	// Filter models based on endpoint health if needed
	if !includeUnavailable {
		unifiedModels, err = a.filterModelsByHealth(ctx, unifiedModels)
		if err != nil {
			http.Error(w, "Failed to filter models by health", http.StatusInternalServerError)
			return
		}
	}

	// A key restricted to some models must not enumerate the rest of the fleet.
	// Configured aliases join the listing first so the same allowlist applies to
	// them: a key that may not request an alias must not see it either.
	unifiedModels = a.withAliases(ctx, unifiedModels, "")
	unifiedModels = filterModelsForIdentity(ctx, unifiedModels)

	// Get converter for the requested format
	modelConverter, err := a.converterFactory.GetConverter(format)
	if err != nil {
		var qpErr *ports.QueryParameterError
		if errors.As(err, &qpErr) {
			http.Error(w, qpErr.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// If endpoint filter is specified by name, resolve to URL
	if filters.Endpoint != "" {
		endpoints, epErr := a.repository.GetAll(ctx)
		if epErr == nil {
			for _, ep := range endpoints {
				if ep.Name == filters.Endpoint {
					filters.Endpoint = ep.URLString
					break
				}
			}
		}
	}

	// Convert models to the requested format
	response, err := modelConverter.ConvertToFormat(unifiedModels, filters)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Note: with include_unavailable=true the converter reports per-model
	// availability. With it false, discovered models from unhealthy endpoints were
	// filtered out above; configured aliases are appended regardless, because they
	// are declared configuration rather than discovery. Their source endpoints
	// carry the backend's real state, so a down endpoint is reported offline.

	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// parseUnifiedModelsQuery parses query parameters for unified models endpoint
func (a *Application) parseUnifiedModelsQuery(qry url.Values) (ports.ModelFilters, bool, error) {
	filters := ports.ModelFilters{
		Endpoint: qry.Get("endpoint"),
		Family:   qry.Get("family"),
		Type:     qry.Get("type"),
	}

	// Parse include_unavailable parameter
	includeUnavailable := false
	if includeStr := qry.Get("include_unavailable"); includeStr == queryValueTrue {
		includeUnavailable = true
	}

	// Parse available filter
	if availStr := qry.Get("available"); availStr != "" {
		switch availStr {
		case queryValueTrue:
			avail := true
			filters.Available = &avail
		case "false":
			avail := false
			filters.Available = &avail
		default:
			return filters, false, errors.New("invalid value for 'available' parameter. Use 'true' or 'false'")
		}
	}

	// Handle legacy capability parameter by mapping to type
	if capability := qry.Get("capability"); capability != "" {
		// Map capabilities to types
		switch strings.ToLower(capability) {
		case "vision", "multimodal":
			filters.Type = "vlm"
		case "embedding", "embeddings", "vector_search":
			filters.Type = "embeddings"
		case "chat", "text_generation", "completion":
			// a capability, not the llm kind: vision models can chat too
			filters.Capability = "chat"
		}
	}

	return filters, includeUnavailable, nil
}

// filterModelsByHealth filters models to only include those from healthy endpoints
func (a *Application) filterModelsByHealth(ctx context.Context, models []*domain.UnifiedModel) ([]*domain.UnifiedModel, error) {
	// Get healthy endpoints
	healthyEndpoints, err := a.repository.GetHealthy(ctx)
	if err != nil {
		return nil, err
	}

	// Create a map of healthy endpoint URLs for fast lookup
	healthyMap := make(map[string]bool)
	for _, ep := range healthyEndpoints {
		healthyMap[ep.URLString] = true
	}

	// Filter models to only include those from healthy endpoints
	filteredModels := make([]*domain.UnifiedModel, 0)
	for _, model := range models {
		hasHealthyEndpoint := false
		for _, source := range model.SourceEndpoints {
			if healthyMap[source.EndpointURL] {
				hasHealthyEndpoint = true
				break
			}
		}
		if hasHealthyEndpoint {
			filteredModels = append(filteredModels, model)
		}
	}

	return filteredModels, nil
}

// safeDiskSize safely converts int64 to uint64, handling negative values
func safeDiskSize(size int64) uint64 {
	if size < 0 {
		return 0
	}
	return uint64(size)
}

// preservedMetadata returns the upstream metadata map safe to expose to
// clients: Olla's internal bookkeeping keys are dropped and the preserved
// upstream object is stripped of host paths and credentials.
func preservedMetadata(model *domain.UnifiedModel) map[string]any {
	if model == nil {
		return nil
	}
	return domain.SanitizedMetadata(model.Metadata)
}

// buildUnifiedModelSummary converts a UnifiedModel to API summary format
func (a *Application) buildUnifiedModelSummary(model *domain.UnifiedModel, endpointNames map[string]string) UnifiedModelSummary {
	summary := UnifiedModelSummary{
		ID:               model.ID,
		Alias:            model.IsAlias,
		Family:           model.Family,
		Variant:          model.Variant,
		Type:             converter.ModelKind(model),
		ParameterSize:    model.ParameterSize,
		ParameterCount:   model.ParameterCount,
		Quantization:     model.Quantization,
		Format:           model.Format,
		Aliases:          model.GetAliasStrings(),
		Capabilities:     model.Capabilities,
		MaxContextLength: model.MaxContextLength,
		TotalDiskSize:    format.Bytes(safeDiskSize(model.DiskSize)),
		LastSeen:         format.TimeAgo(model.LastSeen),
		Endpoints:        make([]string, 0, len(model.SourceEndpoints)),
		LoadedEndpoints:  make([]string, 0),
		InputModalities:  domain.InputModalities(model.Metadata),
		OutputModalities: domain.OutputModalities(model.Metadata),
		ThinkingLevels:   domain.ThinkingLevels(model.Metadata),
		Metadata:         preservedMetadata(model),
	}

	// Process endpoints
	for _, ep := range model.SourceEndpoints {
		endpointName := endpointNames[ep.EndpointURL]
		if endpointName == "" {
			endpointName = ep.EndpointName // Use the endpoint name from the model
		}

		summary.Endpoints = append(summary.Endpoints, endpointName)

		if ep.State == "loaded" {
			summary.LoadedEndpoints = append(summary.LoadedEndpoints, endpointName)
		}
	}

	return summary
}

func (a *Application) unifiedModelByAliasHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Everything after the prefix is the id: Hugging Face style ids such as
	// BAAI/bge-small-en-v1.5 contain slashes, so taking one path segment can
	// never resolve them. URL.Path is already decoded exactly once by net/http
	// (which also rejects malformed escapes before routing), so a raw slash and
	// %2F are equivalent and %252F stays the literal id "%2F".
	modelAlias, found := strings.CutPrefix(r.URL.Path, constants.PathOllaModelsPrefix)
	if !found {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}
	if modelAlias == "" || strings.HasSuffix(modelAlias, "/") {
		http.Error(w, "Model ID or alias required", http.StatusBadRequest)
		return
	}

	// The registry wins over a configured alias of the same name, matching the
	// listing's dedupe: a discovered model (or one of its native aliases) is the
	// real thing, and the alias entry is only a view of it.
	unifiedRegistry, registrySupported := a.modelRegistry.(*registry.UnifiedMemoryModelRegistry)
	if registrySupported {
		if model, err := unifiedRegistry.GetUnifiedModel(ctx, modelAlias); err == nil {
			// A configured alias wins unless the registry resolves the name to the
			// id the listing emits for that model. Otherwise a configured alias that
			// collides with a non-first native alias would be listed as its own
			// entry but answered with the discovered model.
			configuredAlias := a.aliasResolver != nil && a.aliasResolver.IsAlias(modelAlias)
			if !configuredAlias || emittedModelID(model) == modelAlias {
				a.writeUnifiedModelSummary(ctx, w, model)
				return
			}
		}
	}

	// A configured alias is a model in its own right: synthesise it the same way
	// the listings do, so /olla/models/{alias} answers for names that only exist
	// in config.
	if a.aliasResolver != nil && a.aliasResolver.IsAlias(modelAlias) {
		if entry := a.aliasModelEntry(ctx, modelAlias, a.allEndpoints(ctx), nil); entry != nil {
			a.writeUnifiedModelSummary(ctx, w, entry)
			return
		}
	}

	if !registrySupported {
		http.Error(w, "Unified models not supported", http.StatusNotImplemented)
		return
	}
	http.Error(w, "Model not found", http.StatusNotFound)
}

// allEndpoints returns the configured endpoints, or nil when the repository is
// unavailable or fails. Alias resolution treats nil as "no restriction".
func (a *Application) allEndpoints(ctx context.Context) []*domain.Endpoint {
	if a.repository == nil {
		return nil
	}
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		return nil
	}
	return endpoints
}

// writeUnifiedModelSummary resolves endpoint names and writes the detail response.
func (a *Application) writeUnifiedModelSummary(ctx context.Context, w http.ResponseWriter, model *domain.UnifiedModel) {
	endpointNames := make(map[string]string)
	for _, ep := range a.allEndpoints(ctx) {
		endpointNames[ep.URLString] = ep.Name
	}

	summary := a.buildUnifiedModelSummary(model, endpointNames)

	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(summary)
}
