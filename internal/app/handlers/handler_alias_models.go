package handlers

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// aliasModelGetter is implemented by registries that can resolve a model name or
// alias to its unified model. Used to seed an alias listing entry with the
// family, capabilities and context length of the model it stands in for.
type aliasModelGetter interface {
	GetUnifiedModel(ctx context.Context, idOrAlias string) (*domain.UnifiedModel, error)
}

// aliasEndpointNames lists the endpoint names an alias target may pin routing to.
func aliasEndpointNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.Discovery.Static.Endpoints))
	for _, endpoint := range cfg.Discovery.Static.Endpoints {
		if name := strings.TrimSpace(endpoint.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// emittedModelID is the id a listing emits for a model: the first alias when
// there is one, the unified id otherwise. Mirrors the converters so a configured
// alias that duplicates a real model's emitted id is not listed twice.
func emittedModelID(model *domain.UnifiedModel) string {
	if model == nil {
		return ""
	}
	if len(model.Aliases) > 0 {
		return model.Aliases[0].Name
	}
	return model.ID
}

// withAliases appends the configured aliases to a listing as model entries,
// marked as aliases. providerType scopes the entries to the endpoints a
// provider-specific listing can reach; empty means an unscoped listing.
func (a *Application) withAliases(ctx context.Context, models []*domain.UnifiedModel, providerType string) []*domain.UnifiedModel {
	entries := a.aliasModelEntries(ctx, providerType)
	if len(entries) == 0 {
		return models
	}

	existing := make(map[string]struct{}, len(models))
	for _, model := range models {
		existing[emittedModelID(model)] = struct{}{}
	}

	out := make([]*domain.UnifiedModel, 0, len(models)+len(entries))
	out = append(out, models...)
	for _, entry := range entries {
		if _, duplicate := existing[entry.ID]; duplicate {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// aliasModelEntries builds a listing entry for every configured alias that can
// reach at least one endpoint in scope.
func (a *Application) aliasModelEntries(ctx context.Context, providerType string) []*domain.UnifiedModel {
	if a.aliasResolver == nil || a.repository == nil {
		return nil
	}
	endpoints := a.allEndpoints(ctx)

	// A provider-scoped listing only offers aliases whose target lives on a
	// backend of that provider type; otherwise a client would pick an alias the
	// route it came from cannot serve.
	var scope *domain.RequestProfile
	if providerType != "" {
		scope = a.createProviderProfile(providerType)
	}

	names := a.aliasResolver.Names()
	entries := make([]*domain.UnifiedModel, 0, len(names))
	for _, name := range names {
		if entry := a.aliasModelEntry(ctx, name, endpoints, scope); entry != nil {
			entries = append(entries, entry)
		}
	}
	return entries
}

// aliasModelEntry builds the listing entry for one configured alias. Returns nil
// when the alias reaches no endpoint in scope.
func (a *Application) aliasModelEntry(ctx context.Context, aliasName string, endpoints []*domain.Endpoint, scope *domain.RequestProfile) *domain.UnifiedModel {
	if a.aliasResolver == nil || !a.aliasResolver.IsAlias(aliasName) {
		return nil
	}

	endpointToModel, err := a.aliasResolver.ResolveEndpoints(ctx, aliasName, a.modelRegistry, endpoints)
	if err != nil || len(endpointToModel) == 0 {
		return nil
	}

	byURL := make(map[string]*domain.Endpoint, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint != nil {
			byURL[endpoint.GetURLString()] = endpoint
		}
	}

	targets := a.aliasResolver.Targets(aliasName)

	// Seed the entry from a target the registry knows, so the alias looks like the
	// model it stands in for: family, capabilities, context window and the kind
	// that may live only in metadata. The clone's own aliases must not leak
	// through, because a listing emits the first alias as the model id and that
	// has to stay the alias name.
	base := a.aliasBaseModel(ctx, targets)
	var entry *domain.UnifiedModel
	if base != nil {
		entry = base.Clone()
		entry.Aliases = nil
	} else {
		entry = &domain.UnifiedModel{}
	}
	entry.ID = aliasName
	entry.IsAlias = true
	entry.LastSeen = time.Now()
	entry.SourceEndpoints = make([]domain.SourceEndpoint, 0, len(endpointToModel))
	entry.DiskSize = 0

	for endpointURL, modelName := range endpointToModel {
		endpoint := byURL[endpointURL]
		if endpoint == nil {
			continue
		}
		platform := NormaliseProviderType(endpoint.Type)
		if scope != nil && !scope.IsCompatibleWith(platform) {
			continue
		}

		// The endpoint's own health decides availability. A pinned alias resolves
		// without discovery, so the target model's state may be unknown, and a
		// backend that is down must not be reported as available. Strictly healthy,
		// not merely routable: endpoint selection only hands requests to healthy
		// endpoints, so a busy or warming backend cannot serve the alias either.
		healthy := endpoint.Status == domain.StatusHealthy
		state := domain.ModelStateAvailable
		if !healthy {
			state = domain.ModelStateOffline
		}
		source := domain.SourceEndpoint{
			LastSeen:     time.Now(),
			EndpointURL:  endpointURL,
			EndpointName: endpoint.Name,
			NativeName:   modelName,
			Platform:     platform,
			State:        string(state),
			ModelState:   state,
		}
		// When the endpoint is up and the registry knows the model there, carry
		// the real state (loaded, for instance) so the availability filters and
		// loaded-endpoint fields stay honest.
		if known := knownSource(base, endpointURL); known != nil {
			source.DiskSize = known.DiskSize
			if healthy {
				source.ModelState = known.GetEffectiveState()
				source.State = string(source.ModelState)
				source.LastSeen = known.LastSeen
			}
		}
		entry.SourceEndpoints = append(entry.SourceEndpoints, source)
	}

	if len(entry.SourceEndpoints) == 0 {
		return nil
	}

	// Map iteration above is random; a stable order keeps listings and their
	// ETags from churning between requests.
	sort.Slice(entry.SourceEndpoints, func(i, j int) bool {
		if entry.SourceEndpoints[i].EndpointName != entry.SourceEndpoints[j].EndpointName {
			return entry.SourceEndpoints[i].EndpointName < entry.SourceEndpoints[j].EndpointName
		}
		return entry.SourceEndpoints[i].EndpointURL < entry.SourceEndpoints[j].EndpointURL
	})
	entry.DiskSize = entry.GetTotalDiskSize()

	return entry
}

// knownSource returns the base model's view of one endpoint, or nil.
func knownSource(base *domain.UnifiedModel, endpointURL string) *domain.SourceEndpoint {
	if base == nil {
		return nil
	}
	return base.GetEndpointByURL(endpointURL)
}

// aliasBaseModel returns the unified model behind the first alias target the
// registry knows about, or nil when discovery has not seen any of them.
func (a *Application) aliasBaseModel(ctx context.Context, targets []config.AliasTarget) *domain.UnifiedModel {
	getter, ok := a.modelRegistry.(aliasModelGetter)
	if !ok {
		return nil
	}
	for _, target := range targets {
		if target.Model == "" {
			continue
		}
		model, err := getter.GetUnifiedModel(ctx, target.Model)
		if err == nil && model != nil {
			return model
		}
	}
	return nil
}
