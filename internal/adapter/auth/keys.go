// Package auth implements inbound authentication for the proxy API and the
// machine consumers of the internal endpoints.
//
// Two credential kinds, one verifier each:
//
//   - User keys (keys.yaml) authenticate inference clients on /olla/*. Only the
//     sha256 of the token is stored; the token itself is shown once at mint time.
//     Keys carry an optional model/provider allowlist and per-key limits, because
//     a public API's blast radius is bounded by the key record, not by the network.
//   - Service tokens (service-tokens.yaml) authenticate machines against
//     /internal/* (Prometheus scraping, a consumer reading usage). They carry
//     scopes, so a metrics token cannot read usage and vice versa.
//
// Both files are reloaded on mtime change, so revocation takes effect on the next
// request without a restart.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Logger is the subset of the application logger the credential sources use for
// reload errors. Both *slog.Logger and the app's StyledLogger satisfy it.
type Logger interface {
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Identity is an authenticated caller, resolved from a user key.
type Identity struct {
	// Name is the key's name. It is what the usage log records and what reports
	// group by; the token itself is never stored anywhere.
	Name string
	// AllowedModels limits which model names the key may request. Empty or ["*"]
	// allows every model.
	AllowedModels []string
	// AllowedProviders limits which endpoint names/types the key may be routed
	// to. Empty or ["*"] allows every provider.
	AllowedProviders []string
	// MaxConcurrent caps in-flight requests for this key (0 = unlimited).
	MaxConcurrent int
	// RequestsPerMinute caps request rate (0 = unlimited).
	RequestsPerMinute int
	// TokensPerDay caps tokens per UTC day (0 = unlimited). Enforced against the
	// usage recorder's in-memory counter.
	TokensPerDay int64
}

// AllowsModel reports whether the key may use model. Matching is exact, or "*"
// for everything; a trailing "*" makes it a prefix match (e.g. "kimi/*").
func (i Identity) AllowsModel(model string) bool {
	return matchesAny(i.AllowedModels, model)
}

// AllowsProvider reports whether the key may be routed to provider (an endpoint
// name or type).
func (i Identity) AllowsProvider(provider string) bool {
	return matchesAny(i.AllowedProviders, provider)
}

// matchesAny reports whether value matches one of patterns. An empty pattern
// list means "no restriction", which keeps a minimal key file usable.
func matchesAny(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	// Case-insensitive: the body inspector lowercases the requested model name,
	// so an allowlist entry written as "Llama3-70B" would otherwise match nothing.
	// (Backends are case-sensitive, but the authorisation decision is ours.)
	lowerValue := strings.ToLower(value)
	for _, p := range patterns {
		lower := strings.ToLower(p)
		switch {
		case lower == "*" || lower == lowerValue:
			return true
		case strings.HasSuffix(lower, "*") && strings.HasPrefix(lowerValue, strings.TrimSuffix(lower, "*")):
			return true
		}
	}
	return false
}

// keysFile is the on-disk shape of keys.yaml.
type keysFile struct {
	Users []struct {
		Name              string   `yaml:"name"`
		KeySHA256         string   `yaml:"key_sha256"`
		Disabled          bool     `yaml:"disabled"`
		AllowedModels     []string `yaml:"allowed_models"`
		AllowedProviders  []string `yaml:"allowed_providers"`
		MaxConcurrent     int      `yaml:"max_concurrent"`
		RequestsPerMinute int      `yaml:"requests_per_minute"`
		TokensPerDay      int64    `yaml:"tokens_per_day"`
		Note              string   `yaml:"note"`
	} `yaml:"users"`
}

// KeySet is an immutable snapshot of keys.yaml. Lookups are a map access plus a
// constant-time compare.
type KeySet struct {
	byHash map[string]Identity
	// names maps key name -> hash so a disabled entry can be recognised and
	// reported as "disabled" rather than "unknown" in logs (both answer 401).
	names map[string]string
}

// Lookup returns the identity for a bearer token, or false when the token is
// unknown, malformed, or belongs to a disabled entry.
func (k *KeySet) Lookup(token string) (Identity, bool) {
	if k == nil || token == "" {
		return Identity{}, false
	}
	sum := sha256.Sum256([]byte(token))
	id, ok := k.byHash[hex.EncodeToString(sum[:])]
	if !ok {
		return Identity{}, false
	}
	return id, true
}

// Len reports how many active keys the set holds (for the startup summary).
func (k *KeySet) Len() int {
	if k == nil {
		return 0
	}
	return len(k.byHash)
}

// Names returns the active key names in file order, for the security report.
func (k *KeySet) Names() []string {
	if k == nil {
		return nil
	}
	out := make([]string, 0, len(k.byHash))
	for _, id := range k.byHash {
		out = append(out, id.Name)
	}
	return out
}

// Identity returns the identity for a key name. It is a linear scan over the
// active keys, used by the security report; the request path looks up by token.
func (k *KeySet) Identity(name string) (Identity, bool) {
	if k == nil {
		return Identity{}, false
	}
	for _, id := range k.byHash {
		if id.Name == name {
			return id, true
		}
	}
	return Identity{}, false
}

// LoadKeySet reads keys.yaml. A missing file is an error when auth is enabled:
// silently accepting no keys would turn an auth-enabled deployment into a locked
// door with no key, which is confusing; silently accepting all keys would be a
// security hole. Failing at startup is the only safe reading.
func LoadKeySet(path string) (*KeySet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: read keys file %s: %w", path, err)
	}
	var f keysFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("auth: parse keys file %s: %w", path, err)
	}

	set := &KeySet{byHash: make(map[string]Identity, len(f.Users)), names: make(map[string]string, len(f.Users))}
	for i, u := range f.Users {
		name := strings.TrimSpace(u.Name)
		if name == "" {
			return nil, fmt.Errorf("auth: keys file %s: entry %d has no name", path, i+1)
		}
		hash := strings.ToLower(strings.TrimSpace(u.KeySHA256))
		if !isSHA256Hex(hash) {
			return nil, fmt.Errorf("auth: keys file %s: entry %q: key_sha256 must be 64 hex characters", path, name)
		}
		if _, dup := set.names[name]; dup {
			return nil, fmt.Errorf("auth: keys file %s: duplicate key name %q", path, name)
		}
		set.names[name] = hash
		if u.Disabled {
			continue
		}
		set.byHash[hash] = Identity{
			Name:              name,
			AllowedModels:     u.AllowedModels,
			AllowedProviders:  u.AllowedProviders,
			MaxConcurrent:     u.MaxConcurrent,
			RequestsPerMinute: u.RequestsPerMinute,
			TokensPerDay:      u.TokensPerDay,
		}
	}
	return set, nil
}

// CheckSecretFileMode reports an error when path is readable by group or others.
// A credential file with a loose mode is readable by any local user; for a
// session secret that means a forgeable operator session.
func CheckSecretFileMode(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("auth: stat %s: %w", path, err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf("auth: %s has mode %04o; credential files must not be group- or world-readable (chmod 600)", path, mode)
	}
	return nil
}

// isSHA256Hex reports whether s looks like a hex-encoded sha256 digest. This is
// the guard that stops a plaintext token being pasted into the hash field.
func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// HashToken returns the hex sha256 of a bearer token, which is what keys.yaml
// stores. It is exported so the key-minting CLI writes the same encoding.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqual compares two hex digests without leaking where they differ.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// reloadInterval bounds how often the key file is stat'ed. One second is plenty
// for a revocation to land and keeps the hot path syscall-free. A variable so a
// test can force an immediate reload.
var reloadInterval = time.Second

// KeySource hands out the current key set, reloading it when the file changes.
// The stat runs at most once per reloadInterval so a hot request path is not
// doing a syscall per request.
type KeySource struct {
	path string
	// log receives reload errors. Nil is allowed (tests), but the server sets it
	// so a silently-ignored revocation typo is visible in the log.
	log Logger

	mu       sync.RWMutex
	set      *KeySet
	modTime  time.Time
	size     int64
	lastStat time.Time
	lastErr  string
}

// NewKeySource loads the file immediately: a broken key file must fail startup,
// not the first request.
func NewKeySource(path string) (*KeySource, error) {
	ks, mtime, size, err := loadWithStat(path)
	if err != nil {
		return nil, err
	}
	return &KeySource{path: path, set: ks, modTime: mtime, size: size}, nil
}

// SetLogger wires in the logger used for reload errors.
func (s *KeySource) SetLogger(log Logger) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.log = log
	s.mu.Unlock()
}

// Current returns the active key set, reloading it when the file's mtime or size
// changed since the last check.
func (s *KeySource) Current() *KeySet {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	set, modTime, size, lastStat := s.set, s.modTime, s.size, s.lastStat
	s.mu.RUnlock()

	// Rate-limit the stat: one per second is plenty for a revocation to land.
	if time.Since(lastStat) < reloadInterval {
		return set
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastStat = time.Now()

	info, err := os.Stat(s.path)
	if err != nil {
		// Keep the last good set: a transient read error must not lock everyone
		// out of a running instance.
		return s.set
	}
	if info.ModTime().Equal(modTime) && info.Size() == size {
		return s.set
	}
	ks, mtime, sz, err := loadWithStat(s.path)
	if err != nil {
		// Same reasoning: a bad edit keeps the previous keys in force until it
		// is fixed, rather than accepting an empty set. Say so: otherwise a
		// revocation that fails to parse leaves the old key valid in silence.
		if err.Error() != s.lastErr && s.log != nil {
			s.log.Error("auth: keys file reload failed; previous keys stay in force", "path", s.path, "error", err)
		}
		s.lastErr = err.Error()
		return s.set
	}
	s.set, s.modTime, s.size = ks, mtime, sz
	return s.set
}

// LastError returns the most recent reload error, for the security report.
func (s *KeySource) LastError() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr
}

func loadWithStat(path string) (*KeySet, time.Time, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, 0, fmt.Errorf("auth: stat keys file %s: %w", path, err)
	}
	ks, err := LoadKeySet(path)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	return ks, info.ModTime(), info.Size(), nil
}
