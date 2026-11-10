package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeKeys writes a keys file and returns its path.
func writeKeys(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	return path
}

func TestLoadKeySetLookup(t *testing.T) {
	token := "test-token-abc"
	path := writeKeys(t, `
users:
  - name: nat
    key_sha256: `+HashToken(token)+`
    allowed_models: ["default-model"]
    max_concurrent: 4
    requests_per_minute: 60
    tokens_per_day: 1000
  - name: disabled-key
    key_sha256: `+HashToken("disabled-token")+`
    disabled: true
`)

	set, err := LoadKeySet(path)
	if err != nil {
		t.Fatalf("LoadKeySet: %v", err)
	}
	if set.Len() != 1 {
		t.Fatalf("active keys = %d, want 1", set.Len())
	}

	id, ok := set.Lookup(token)
	if !ok {
		t.Fatal("valid token did not resolve")
	}
	if id.Name != "nat" || id.MaxConcurrent != 4 || id.RequestsPerMinute != 60 || id.TokensPerDay != 1000 {
		t.Errorf("unexpected identity: %+v", id)
	}
	if !id.AllowsModel("default-model") {
		t.Error("allowlisted model was refused")
	}
	if id.AllowsModel("other-model") {
		t.Error("model outside the allowlist was allowed")
	}

	if _, ok := set.Lookup("disabled-token"); ok {
		t.Error("a disabled entry still authenticates")
	}
	if _, ok := set.Lookup(""); ok {
		t.Error("an empty token authenticates")
	}
	if _, ok := set.Lookup("wrong"); ok {
		t.Error("an unknown token authenticates")
	}
}

func TestLoadKeySetRejectsBadEntries(t *testing.T) {
	cases := map[string]string{
		"no name": `
users:
  - key_sha256: ` + HashToken("x") + `
`,
		"short hash": `
users:
  - name: nat
    key_sha256: abc123
`,
		"plaintext token in hash field": `
users:
  - name: nat
    key_sha256: my-secret-token
`,
		"duplicate name": `
users:
  - name: nat
    key_sha256: ` + HashToken("a") + `
  - name: nat
    key_sha256: ` + HashToken("b") + `
`,
	}
	for name, body := range cases {
		if _, err := LoadKeySet(writeKeys(t, body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestLoadKeySetMissingFile(t *testing.T) {
	if _, err := LoadKeySet(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("a missing keys file must be an error when auth is enabled")
	}
}

func TestIdentityAllowlists(t *testing.T) {
	id := Identity{Name: "k"}
	if !id.AllowsModel("anything") {
		t.Error("an empty allowlist should allow everything")
	}

	wild := Identity{AllowedModels: []string{"*"}}
	if !wild.AllowsModel("anything") {
		t.Error(`["*"] should allow everything`)
	}

	prefix := Identity{AllowedModels: []string{"kimi/*"}}
	if !prefix.AllowsModel("kimi/k3") {
		t.Error("prefix pattern did not match")
	}
	if prefix.AllowsModel("raven/model") {
		t.Error("prefix pattern matched the wrong model")
	}

	exact := Identity{AllowedProviders: []string{"typhon-8003", "vllm"}}
	if !exact.AllowsProvider("typhon-8003") || !exact.AllowsProvider("vllm") {
		t.Error("exact provider match failed")
	}
	if exact.AllowsProvider("pegasus-llama") {
		t.Error("provider outside the allowlist was allowed")
	}
}

func TestKeySourceReloadsOnChange(t *testing.T) {
	old := reloadInterval
	reloadInterval = 0
	defer func() { reloadInterval = old }()

	path := writeKeys(t, `
users:
  - name: first
    key_sha256: `+HashToken("one")+`
`)
	src, err := NewKeySource(path)
	if err != nil {
		t.Fatalf("NewKeySource: %v", err)
	}
	if _, ok := src.Current().Lookup("one"); !ok {
		t.Fatal("initial key missing")
	}

	// Revoke the first key and add a second.
	if err := os.WriteFile(path, []byte(`
users:
  - name: second
    key_sha256: `+HashToken("two")+`
`), 0o600); err != nil {
		t.Fatalf("rewrite keys: %v", err)
	}
	// Ensure a distinct mtime even on a coarse-grained filesystem.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	if _, ok := src.Current().Lookup("one"); ok {
		t.Error("revoked key still authenticates after reload")
	}
	if _, ok := src.Current().Lookup("two"); !ok {
		t.Error("new key missing after reload")
	}
}

func TestKeySourceKeepsLastGoodSetOnBadEdit(t *testing.T) {
	old := reloadInterval
	reloadInterval = 0
	defer func() { reloadInterval = old }()

	path := writeKeys(t, `
users:
  - name: first
    key_sha256: `+HashToken("one")+`
`)
	src, err := NewKeySource(path)
	if err != nil {
		t.Fatalf("NewKeySource: %v", err)
	}

	if err := os.WriteFile(path, []byte("users: [{name: broken}"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// The bad edit must not lock the running instance out.
	if _, ok := src.Current().Lookup("one"); !ok {
		t.Error("last good key set was dropped after a bad edit")
	}
	if src.LastError() == "" {
		t.Error("the reload error was not recorded for the security report")
	}
}

func TestLoadServiceSetScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	if err := os.WriteFile(path, []byte(`
tokens:
  - name: prometheus
    token_sha256: `+HashToken("scrape-token")+`
    scopes: [metrics]
  - name: kunguru-users
    token_sha256: `+HashToken("usage-token")+`
    scopes: [usage]
  - name: off
    token_sha256: `+HashToken("off-token")+`
    scopes: [metrics]
    disabled: true
`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	set, err := LoadServiceSet(path)
	if err != nil {
		t.Fatalf("LoadServiceSet: %v", err)
	}

	id, ok := set.Lookup("scrape-token")
	if !ok || id.Name != "prometheus" {
		t.Fatalf("scrape token: %+v %v", id, ok)
	}
	if !id.HasScope(ScopeMetrics) {
		t.Error("metrics scope missing")
	}
	if id.HasScope(ScopeUsage) {
		t.Error("a metrics token must not carry the usage scope")
	}
	if _, ok := set.Lookup("off-token"); ok {
		t.Error("a disabled service token still authenticates")
	}
}

func TestLoadServiceSetRejectsUnknownScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	if err := os.WriteFile(path, []byte(`
tokens:
  - name: bad
    token_sha256: `+HashToken("t")+`
    scopes: [root]
`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := LoadServiceSet(path); err == nil {
		t.Fatal("an unknown scope should be a startup error")
	}
}

func TestIdentityContext(t *testing.T) {
	id := Identity{Name: "nat"}
	ctx := WithIdentity(t.Context(), id)
	got, ok := IdentityFrom(ctx)
	if !ok || got.Name != "nat" {
		t.Fatalf("IdentityFrom = %+v %v", got, ok)
	}
	if _, ok := IdentityFrom(t.Context()); ok {
		t.Error("an empty context must not carry an identity")
	}
}

func TestHashTokenIsStable(t *testing.T) {
	// The CLI writes this hash and the loader looks it up, so it must be the
	// plain lowercase hex sha256 of the token bytes.
	got := HashToken("hello")
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got != want {
		t.Errorf("HashToken(hello) = %s, want %s", got, want)
	}
	if !strings.HasPrefix(got, "2cf2") {
		t.Errorf("unexpected hash: %s", got)
	}
}
