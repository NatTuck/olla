package config

import (
	"strings"
	"testing"
)

func TestParseAliasTarget(t *testing.T) {
	endpoints := map[string]struct{}{"typhon-8002": {}}

	tests := []struct {
		name         string
		raw          string
		wantEndpoint string
		wantModel    string
	}{
		{name: "plain model", raw: "gpt-oss:120b", wantModel: "gpt-oss:120b"},
		{name: "endpoint scoped", raw: "typhon-8002/fast-flash", wantEndpoint: "typhon-8002", wantModel: "fast-flash"},
		{name: "model id with unknown prefix stays plain", raw: "BAAI/bge-small-en-v1.5", wantModel: "BAAI/bge-small-en-v1.5"},
		{name: "model id with several slashes keeps the rest", raw: "typhon-8002/meta-llama/Llama-3.1-8B", wantEndpoint: "typhon-8002", wantModel: "meta-llama/Llama-3.1-8B"},
		{name: "known endpoint with empty model stays plain", raw: "typhon-8002/", wantModel: "typhon-8002/"},
		{name: "no slash", raw: "fast-flash", wantModel: "fast-flash"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseAliasTarget(tt.raw, endpoints)
			if got.Endpoint != tt.wantEndpoint || got.Model != tt.wantModel {
				t.Fatalf("ParseAliasTarget(%q) = %+v, want endpoint %q model %q", tt.raw, got, tt.wantEndpoint, tt.wantModel)
			}
		})
	}
}

func TestAliasTarget_String(t *testing.T) {
	if got := (AliasTarget{Model: "fast-flash"}).String(); got != "fast-flash" {
		t.Errorf("plain target rendered as %q", got)
	}
	if got := (AliasTarget{Endpoint: "typhon-8002", Model: "fast-flash"}).String(); got != "typhon-8002/fast-flash" {
		t.Errorf("scoped target rendered as %q", got)
	}
}

func TestEndpointNameCounts(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Discovery.Static.Endpoints = []EndpointConfig{
		{Name: "typhon-8002", URL: "http://typhon:8002"},
		{Name: "typhon-8002", URL: "http://typhon:8003"},
		{Name: "", URL: "http://unnamed:8004"},
	}

	counts := cfg.EndpointNameCounts()
	if counts["typhon-8002"] != 2 {
		t.Errorf("expected two endpoints named typhon-8002, got %d", counts["typhon-8002"])
	}
	if _, ok := counts[""]; ok {
		t.Error("unnamed endpoints must not produce a name entry")
	}
	if _, ok := cfg.EndpointNameSet()["typhon-8002"]; !ok {
		t.Error("expected typhon-8002 in the name set")
	}
}

func TestValidateModelAliases_EndpointScoped(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Discovery.Static.Endpoints = []EndpointConfig{{Name: "typhon-8002", URL: "http://typhon:8002"}}
	cfg.ModelAliases = map[string][]string{
		"fast-flash": {"typhon-8002/fast-flash"},
		"hf-model":   {"BAAI/bge-small-en-v1.5"},
	}
	if err := cfg.ValidateModelAliases(); err != nil {
		t.Fatalf("expected endpoint-scoped alias to validate, got %v", err)
	}
}

func TestValidateModelAliases_EndpointScopedEmptyModel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Discovery.Static.Endpoints = []EndpointConfig{{Name: "typhon-8002", URL: "http://typhon:8002"}}
	cfg.ModelAliases = map[string][]string{"fast-flash": {"typhon-8002/"}}

	err := cfg.ValidateModelAliases()
	if err == nil || !strings.Contains(err.Error(), "empty model name") {
		t.Fatalf("expected empty-model error, got %v", err)
	}
}

func TestValidateModelAliases_AmbiguousEndpointName(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Discovery.Static.Endpoints = []EndpointConfig{
		{Name: "typhon-8002", URL: "http://typhon:8002"},
		{Name: "typhon-8002", URL: "http://typhon:8003"},
	}
	cfg.ModelAliases = map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}}

	err := cfg.ValidateModelAliases()
	if err == nil || !strings.Contains(err.Error(), "share") {
		t.Fatalf("expected ambiguous endpoint error, got %v", err)
	}
}

func TestValidateModelAliases_WhitespaceTarget(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ModelAliases = map[string][]string{"fast-flash": {" fast-flash"}}

	err := cfg.ValidateModelAliases()
	if err == nil || !strings.Contains(err.Error(), "whitespace") {
		t.Fatalf("expected whitespace error, got %v", err)
	}
}
