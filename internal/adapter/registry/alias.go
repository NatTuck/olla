package registry

import (
	"context"
	"sort"
	"strings"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

// AliasResolver resolves model aliases to actual model names and their endpoints.
// It sits between the handler and the model registry to transparently expand aliases
// into the concrete model names that backends recognise.
type AliasResolver struct {
	// aliases maps a virtual model name to its parsed targets. Parsing happens
	// once, here, because the endpoint names it depends on are static config.
	aliases map[string][]config.AliasTarget
	logger  logger.StyledLogger
}

// NewAliasResolver creates a resolver with no endpoint names, so every target is
// treated as a plain model name. Kept for callers that have no endpoint config to
// hand (tests, mostly); the application uses NewAliasResolverWithEndpoints.
func NewAliasResolver(aliases map[string][]string, logger logger.StyledLogger) *AliasResolver {
	return NewAliasResolverWithEndpoints(aliases, nil, logger)
}

// NewAliasResolverWithEndpoints creates a resolver that understands
// endpoint-scoped targets ("typhon-8002/fast-flash") using the names of the
// configured endpoints. Returns nil if no aliases are configured, allowing
// callers to skip alias logic entirely.
func NewAliasResolverWithEndpoints(aliases map[string][]string, endpointNames []string, logger logger.StyledLogger) *AliasResolver {
	if len(aliases) == 0 {
		return nil
	}

	names := make(map[string]struct{}, len(endpointNames))
	for _, name := range endpointNames {
		if name = strings.TrimSpace(name); name != "" {
			names[name] = struct{}{}
		}
	}

	resolver := &AliasResolver{
		aliases: make(map[string][]config.AliasTarget, len(aliases)),
		logger:  logger,
	}
	for aliasName, targets := range aliases {
		parsed := make([]config.AliasTarget, 0, len(targets))
		for _, raw := range targets {
			target := config.ParseAliasTarget(raw, names)
			parsed = append(parsed, target)
			if logger == nil {
				continue
			}
			// An endpoint-scoped target decides routing on its own, so it is worth
			// a line at the default level: an operator can see exactly which backend
			// a target with a slash was pinned to. Plain targets log at debug.
			if target.Endpoint != "" {
				logger.Info("Model alias pinned to endpoint",
					"alias", aliasName,
					"endpoint", target.Endpoint,
					"model", target.Model)
				continue
			}
			if strings.Contains(raw, "/") {
				// A slash-bearing target that did not match an endpoint name is a
				// model id (Qwen/Qwen3-8B) or a mistyped endpoint. Log it at the
				// default level so the interpretation is visible at startup.
				logger.Info("Model alias target is a model name, not an endpoint pin",
					"alias", aliasName,
					"target", target.Model)
				continue
			}
			logger.Debug("Model alias target parsed",
				"alias", aliasName,
				"target", target.String(),
				"endpoint", target.Endpoint,
				"model", target.Model)
		}
		resolver.aliases[aliasName] = parsed
	}

	return resolver
}

// IsAlias returns true if the given model name is a configured alias
func (r *AliasResolver) IsAlias(modelName string) bool {
	_, ok := r.aliases[modelName]
	return ok
}

// Names returns the configured alias names in sorted order, so listings built
// from them are stable between requests.
func (r *AliasResolver) Names() []string {
	names := make([]string, 0, len(r.aliases))
	for name := range r.aliases {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Targets returns the parsed targets of an alias, or nil when the name is not
// a configured alias.
func (r *AliasResolver) Targets(aliasName string) []config.AliasTarget {
	return r.aliases[aliasName]
}

// EndpointScoped reports whether every target of the alias pins a named endpoint.
// Such an alias is explicit routing: if none of those endpoints can serve it, the
// request must be rejected rather than handed to a different backend.
func (r *AliasResolver) EndpointScoped(aliasName string) bool {
	targets := r.aliases[aliasName]
	if len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		if target.Endpoint == "" {
			return false
		}
	}
	return true
}

// ResolveEndpoints maps the endpoints an alias can use to the model name each
// endpoint knows. available is the set of endpoints eligible for this request or
// listing: an endpoint-scoped target matches one of them by name, and an unscoped
// target is resolved through the registry then narrowed to the same set.
//
// The returned map is keyed by endpoint URL so the proxy can rewrite the request
// body for whichever backend the load balancer picks.
func (r *AliasResolver) ResolveEndpoints(
	ctx context.Context,
	aliasName string,
	registry domain.ModelRegistry,
	available []*domain.Endpoint,
) (map[string]string, error) {
	targets := r.aliases[aliasName]
	if len(targets) == 0 {
		return nil, nil
	}

	// endpointToModel maps endpoint URL → actual model name for that endpoint
	endpointToModel := make(map[string]string)

	// Index the eligible endpoints by name for endpoint-scoped targets, and by
	// URL for the unscoped ones, so both forms are answered without rescanning
	// the slice per target. A nil available means "no restriction"; an empty
	// non-nil slice means nothing is eligible.
	var byName map[string]*domain.Endpoint
	var byURL map[string]struct{}
	if available != nil {
		byURL = make(map[string]struct{}, len(available))
		byName = make(map[string]*domain.Endpoint, len(available))
		for _, endpoint := range available {
			if endpoint == nil {
				continue
			}
			byURL[endpoint.GetURLString()] = struct{}{}
			// Trimmed to match how the configured endpoint names are parsed and
			// counted, so a name with stray whitespace cannot parse as pinned at
			// startup and then fail to match at request time.
			if name := strings.TrimSpace(endpoint.Name); name != "" {
				if _, exists := byName[name]; !exists {
					byName[name] = endpoint
				}
			}
		}
	}

	for _, target := range targets {
		if target.Endpoint != "" {
			// Explicit routing: the operator named the backend, so no registry
			// lookup is involved. This also keeps endpoint-scoped aliases usable
			// when model discovery has not seen the model yet.
			endpoint, ok := byName[target.Endpoint]
			if !ok {
				r.logDebug("Alias target endpoint is not eligible", "alias", aliasName,
					"endpoint", target.Endpoint, "model", target.Model)
				continue
			}
			if _, exists := endpointToModel[endpoint.GetURLString()]; !exists {
				endpointToModel[endpoint.GetURLString()] = target.Model
			}
			continue
		}

		if registry == nil {
			// No registry to consult: only endpoint-scoped targets can resolve.
			r.logDebug("No model registry available for aliased model", "alias", aliasName,
				"model", target.Model)
			continue
		}

		endpoints, err := registry.GetEndpointsForModel(ctx, target.Model)
		if err != nil {
			r.logDebug("Failed to get endpoints for aliased model", "alias", aliasName,
				"model", target.Model, "error", err)
			continue
		}

		for _, endpointURL := range endpoints {
			// First model found for an endpoint wins - this ensures deterministic
			// behaviour when multiple aliased names resolve to the same endpoint
			if _, exists := endpointToModel[endpointURL]; exists {
				continue
			}
			// Only endpoints eligible for this request or listing may be selected;
			// nil available means the caller has already done the narrowing.
			if byURL != nil {
				if _, ok := byURL[endpointURL]; !ok {
					continue
				}
			}
			endpointToModel[endpointURL] = target.Model
		}
	}

	if len(endpointToModel) > 0 {
		r.logDebug("Resolved model alias to endpoints",
			"alias", aliasName,
			"endpoint_count", len(endpointToModel))
	}

	return endpointToModel, nil
}

func (r *AliasResolver) logDebug(msg string, args ...any) {
	if r.logger != nil {
		r.logger.Debug(msg, args...)
	}
}
