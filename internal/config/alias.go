package config

import (
	"strings"
)

// AliasTarget is one parsed target of a model alias.
//
// Endpoint pins routing to a single named backend; empty means any endpoint
// that serves Model. The distinction only exists for operators: config keeps
// targets as plain strings, and the endpoint name is whatever comes before the
// first "/" in that string when it matches a configured endpoint name.
type AliasTarget struct {
	Endpoint string
	Model    string
}

// String renders the target the way it is written in config.
func (t AliasTarget) String() string {
	if t.Endpoint == "" {
		return t.Model
	}
	return t.Endpoint + "/" + t.Model
}

// ParseAliasTarget splits an alias target into an optional endpoint name and a
// model name.
//
// A target is endpoint-scoped only when the text before the first "/" is a
// configured endpoint name. Model ids that contain slashes (BAAI/bge-small-en)
// therefore keep working as plain model names, and an alias whose target names
// a backend keeps the endpoint name readable in config as
// "typhon-8002/fast-flash".
func ParseAliasTarget(raw string, endpointNames map[string]struct{}) AliasTarget {
	endpoint, model, found := strings.Cut(raw, "/")
	if !found || model == "" {
		return AliasTarget{Model: raw}
	}
	if _, ok := endpointNames[endpoint]; !ok {
		return AliasTarget{Model: raw}
	}
	return AliasTarget{Endpoint: endpoint, Model: model}
}

// EndpointNameCounts counts the named endpoints in the static endpoint config.
// Names are optional and not unique-validated today, so the count lets alias
// validation refuse a target that would be ambiguous between two backends.
func (c *Config) EndpointNameCounts() map[string]int {
	counts := make(map[string]int, len(c.Discovery.Static.Endpoints))
	for _, endpoint := range c.Discovery.Static.Endpoints {
		if name := strings.TrimSpace(endpoint.Name); name != "" {
			counts[name]++
		}
	}
	return counts
}

// EndpointNameSet is EndpointNameCounts reduced to the names themselves.
func (c *Config) EndpointNameSet() map[string]struct{} {
	counts := c.EndpointNameCounts()
	names := make(map[string]struct{}, len(counts))
	for name := range counts {
		names[name] = struct{}{}
	}
	return names
}
