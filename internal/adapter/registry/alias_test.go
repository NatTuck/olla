package registry

import (
	"context"
	"net/url"
	"testing"

	"github.com/thushan/olla/internal/core/domain"
)

func TestNewAliasResolver_NilWhenEmpty(t *testing.T) {
	resolver := NewAliasResolver(nil, createTestLogger())
	if resolver != nil {
		t.Error("expected nil resolver for nil aliases")
	}

	resolver = NewAliasResolver(map[string][]string{}, createTestLogger())
	if resolver != nil {
		t.Error("expected nil resolver for empty aliases")
	}
}

func TestNewAliasResolver_Created(t *testing.T) {
	aliases := map[string][]string{
		"my-model": {"model-a", "model-b"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())
	if resolver == nil {
		t.Fatal("expected non-nil resolver")
	}
}

func TestAliasResolver_IsAlias(t *testing.T) {
	aliases := map[string][]string{
		"gpt-oss-120b": {"gpt-oss:120b", "gpt-oss-120b-MLX"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())

	if !resolver.IsAlias("gpt-oss-120b") {
		t.Error("expected gpt-oss-120b to be an alias")
	}
	if resolver.IsAlias("unknown-model") {
		t.Error("expected unknown-model to not be an alias")
	}
	// actual model names are not aliases themselves
	if resolver.IsAlias("gpt-oss:120b") {
		t.Error("expected actual model name gpt-oss:120b to not be an alias")
	}
}

func TestAliasResolver_ResolveEndpoints(t *testing.T) {
	aliases := map[string][]string{
		"gpt-oss-120b": {"gpt-oss:120b", "gpt-oss-120b-MLX", "gguf_gpt_oss_120b.gguf"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())
	ctx := context.Background()

	// Create a registry with some models registered
	reg := NewMemoryModelRegistry(createTestLogger())
	_ = reg.RegisterModel(ctx, "http://ollama:11434", &domain.ModelInfo{Name: "gpt-oss:120b"})
	_ = reg.RegisterModel(ctx, "http://lmstudio:1234", &domain.ModelInfo{Name: "gpt-oss-120b-MLX"})

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "gpt-oss-120b", reg, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(endpointToModel) != 2 {
		t.Errorf("expected 2 endpoints, got %d", len(endpointToModel))
	}

	if model, ok := endpointToModel["http://ollama:11434"]; !ok || model != "gpt-oss:120b" {
		t.Errorf("expected ollama endpoint to map to gpt-oss:120b, got %q", model)
	}

	if model, ok := endpointToModel["http://lmstudio:1234"]; !ok || model != "gpt-oss-120b-MLX" {
		t.Errorf("expected lmstudio endpoint to map to gpt-oss-120b-MLX, got %q", model)
	}
}

func TestAliasResolver_ResolveEndpoints_NoMatches(t *testing.T) {
	aliases := map[string][]string{
		"gpt-oss-120b": {"model-not-registered"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())
	ctx := context.Background()

	reg := NewMemoryModelRegistry(createTestLogger())

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "gpt-oss-120b", reg, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(endpointToModel) != 0 {
		t.Errorf("expected 0 endpoints, got %d", len(endpointToModel))
	}
}

func TestAliasResolver_ResolveEndpoints_SameEndpointMultipleModels(t *testing.T) {
	// When the same endpoint has multiple aliased models, the first one found wins
	aliases := map[string][]string{
		"gpt-oss-120b": {"gpt-oss:120b", "gpt-oss-120b"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())
	ctx := context.Background()

	reg := NewMemoryModelRegistry(createTestLogger())
	_ = reg.RegisterModel(ctx, "http://endpoint:1234", &domain.ModelInfo{Name: "gpt-oss:120b"})
	_ = reg.RegisterModel(ctx, "http://endpoint:1234", &domain.ModelInfo{Name: "gpt-oss-120b"})

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "gpt-oss-120b", reg, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(endpointToModel) != 1 {
		t.Errorf("expected 1 endpoint, got %d", len(endpointToModel))
	}

	// first model in alias list should win
	if model := endpointToModel["http://endpoint:1234"]; model != "gpt-oss:120b" {
		t.Errorf("expected first alias model gpt-oss:120b, got %q", model)
	}
}

func TestAliasResolver_AliasNameSameAsActualModel(t *testing.T) {
	// When the alias name is also one of the actual model names (self-reference)
	// this should work correctly - the alias should resolve to all endpoints
	aliases := map[string][]string{
		"gpt-oss-120b": {"gpt-oss:120b", "gpt-oss-120b"},
	}
	resolver := NewAliasResolver(aliases, createTestLogger())
	ctx := context.Background()

	reg := NewMemoryModelRegistry(createTestLogger())
	// ollama endpoint has the model as gpt-oss:120b
	_ = reg.RegisterModel(ctx, "http://ollama:11434", &domain.ModelInfo{Name: "gpt-oss:120b"})
	// lmstudio endpoint has the model as gpt-oss-120b (same as alias name)
	_ = reg.RegisterModel(ctx, "http://lmstudio:1234", &domain.ModelInfo{Name: "gpt-oss-120b"})

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "gpt-oss-120b", reg, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(endpointToModel) != 2 {
		t.Errorf("expected 2 endpoints, got %d", len(endpointToModel))
	}

	// ollama should get gpt-oss:120b (its native model name)
	if model := endpointToModel["http://ollama:11434"]; model != "gpt-oss:120b" {
		t.Errorf("expected ollama to get gpt-oss:120b, got %q", model)
	}

	// lmstudio should get gpt-oss-120b (its native model name)
	if model := endpointToModel["http://lmstudio:1234"]; model != "gpt-oss-120b" {
		t.Errorf("expected lmstudio to get gpt-oss-120b, got %q", model)
	}
}

func testAliasEndpoint(name, rawURL, endpointType string) *domain.Endpoint {
	parsed, _ := url.Parse(rawURL)
	return &domain.Endpoint{
		Name:      name,
		URL:       parsed,
		URLString: rawURL,
		Type:      endpointType,
	}
}

func TestNewAliasResolverWithEndpoints_ParsesEndpointScopedTargets(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{
			"fast-flash": {"typhon-8002/fast-flash"},
			"hf-model":   {"BAAI/bge-small-en-v1.5"},
		},
		[]string{"typhon-8002"},
		createTestLogger(),
	)
	if resolver == nil {
		t.Fatal("expected non-nil resolver")
	}

	targets := resolver.Targets("fast-flash")
	if len(targets) != 1 || targets[0].Endpoint != "typhon-8002" || targets[0].Model != "fast-flash" {
		t.Fatalf("unexpected parsed target: %+v", targets)
	}
	if !resolver.EndpointScoped("fast-flash") {
		t.Error("expected fast-flash to be endpoint-scoped")
	}

	// A model id whose first segment is not an endpoint name stays a plain model.
	targets = resolver.Targets("hf-model")
	if len(targets) != 1 || targets[0].Endpoint != "" || targets[0].Model != "BAAI/bge-small-en-v1.5" {
		t.Fatalf("expected plain model target, got %+v", targets)
	}
	if resolver.EndpointScoped("hf-model") {
		t.Error("expected hf-model not to be endpoint-scoped")
	}
}

func TestAliasResolver_ResolveEndpoints_EndpointScoped(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"},
		createTestLogger(),
	)
	ctx := context.Background()

	// The model is known on two backends; only the named one may be selected.
	reg := NewMemoryModelRegistry(createTestLogger())
	_ = reg.RegisterModel(ctx, "http://typhon:8002", &domain.ModelInfo{Name: "fast-flash"})
	_ = reg.RegisterModel(ctx, "http://other:8002", &domain.ModelInfo{Name: "fast-flash"})

	available := []*domain.Endpoint{
		testAliasEndpoint("typhon-8002", "http://typhon:8002", domain.ProfileVLLM),
		testAliasEndpoint("other-8002", "http://other:8002", domain.ProfileVLLM),
	}

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "fast-flash", reg, available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(endpointToModel) != 1 {
		t.Fatalf("expected only the named endpoint, got %v", endpointToModel)
	}
	if model := endpointToModel["http://typhon:8002"]; model != "fast-flash" {
		t.Errorf("expected fast-flash on typhon-8002, got %q", model)
	}
}

func TestAliasResolver_ResolveEndpoints_EndpointScopedNeedsNoDiscovery(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"},
		createTestLogger(),
	)

	// An empty registry: explicit routing is an operator assertion, not a discovery one.
	reg := NewMemoryModelRegistry(createTestLogger())
	available := []*domain.Endpoint{testAliasEndpoint("typhon-8002", "http://typhon:8002", domain.ProfileVLLM)}

	endpointToModel, err := resolver.ResolveEndpoints(context.Background(), "fast-flash", reg, available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpointToModel["http://typhon:8002"] != "fast-flash" {
		t.Errorf("expected explicit target to resolve without discovery, got %v", endpointToModel)
	}
}

func TestAliasResolver_ResolveEndpoints_EndpointScopedAbsentEndpoint(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"},
		createTestLogger(),
	)
	reg := NewMemoryModelRegistry(createTestLogger())

	// The named endpoint is not among the candidates (unhealthy or out of scope).
	available := []*domain.Endpoint{testAliasEndpoint("other-8002", "http://other:8002", domain.ProfileVLLM)}

	endpointToModel, err := resolver.ResolveEndpoints(context.Background(), "fast-flash", reg, available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(endpointToModel) != 0 {
		t.Errorf("expected no endpoints, got %v", endpointToModel)
	}
}

func TestAliasResolver_ResolveEndpoints_PlainTargetNarrowedToAvailable(t *testing.T) {
	resolver := NewAliasResolver(map[string][]string{"gpt-oss-120b": {"gpt-oss:120b"}}, createTestLogger())
	ctx := context.Background()
	reg := NewMemoryModelRegistry(createTestLogger())
	_ = reg.RegisterModel(ctx, "http://ollama:11434", &domain.ModelInfo{Name: "gpt-oss:120b"})
	_ = reg.RegisterModel(ctx, "http://ollama2:11434", &domain.ModelInfo{Name: "gpt-oss:120b"})

	available := []*domain.Endpoint{testAliasEndpoint("ollama", "http://ollama:11434", domain.ProfileOllama)}
	endpointToModel, err := resolver.ResolveEndpoints(ctx, "gpt-oss-120b", reg, available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(endpointToModel) != 1 || endpointToModel["http://ollama:11434"] != "gpt-oss:120b" {
		t.Errorf("expected only the available endpoint, got %v", endpointToModel)
	}
}

func TestAliasResolver_ResolveEndpoints_MixedTargets(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{
			"mixed": {"typhon-8002/fast-flash", "shared-model"},
		},
		[]string{"typhon-8002"},
		createTestLogger(),
	)
	ctx := context.Background()

	reg := NewMemoryModelRegistry(createTestLogger())
	_ = reg.RegisterModel(ctx, "http://other:8002", &domain.ModelInfo{Name: "shared-model"})

	available := []*domain.Endpoint{
		testAliasEndpoint("typhon-8002", "http://typhon:8002", domain.ProfileVLLM),
		testAliasEndpoint("other-8002", "http://other:8002", domain.ProfileVLLM),
	}

	endpointToModel, err := resolver.ResolveEndpoints(ctx, "mixed", reg, available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpointToModel["http://typhon:8002"] != "fast-flash" {
		t.Errorf("pinned target should map its endpoint to fast-flash, got %v", endpointToModel)
	}
	if endpointToModel["http://other:8002"] != "shared-model" {
		t.Errorf("plain target should map the other endpoint to shared-model, got %v", endpointToModel)
	}
	if resolver.EndpointScoped("mixed") {
		t.Error("an alias with a plain target must not be treated as endpoint-scoped")
	}
}

func TestAliasResolver_ResolveEndpoints_TrimsEndpointName(t *testing.T) {
	resolver := NewAliasResolverWithEndpoints(
		map[string][]string{"fast-flash": {"typhon-8002/fast-flash"}},
		[]string{"typhon-8002"},
		createTestLogger(),
	)

	// A stray space in the endpoint name must not stop the pin from matching.
	available := []*domain.Endpoint{testAliasEndpoint(" typhon-8002 ", "http://typhon:8002", domain.ProfileVLLM)}
	endpointToModel, err := resolver.ResolveEndpoints(context.Background(), "fast-flash", NewMemoryModelRegistry(createTestLogger()), available)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpointToModel["http://typhon:8002"] != "fast-flash" {
		t.Errorf("expected the pin to match a padded endpoint name, got %v", endpointToModel)
	}
}
