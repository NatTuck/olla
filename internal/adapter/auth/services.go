package auth

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Service token scopes. A token carries the set of internal surfaces it may read.
const (
	// ScopeMetrics allows /internal/metrics (Prometheus scraping).
	ScopeMetrics = "metrics"
	// ScopeUsage allows /internal/stats/usage (usage reporting).
	ScopeUsage = "usage"
	// ScopeStatus allows /internal/status* and /internal/stats/*.
	ScopeStatus = "status"
)

// ServiceIdentity is an authenticated machine consumer.
type ServiceIdentity struct {
	Name   string
	Scopes []string
}

// HasScope reports whether the token carries scope.
func (s ServiceIdentity) HasScope(scope string) bool {
	for _, got := range s.Scopes {
		if got == "*" || got == scope {
			return true
		}
	}
	return false
}

// servicesFile is the on-disk shape of service-tokens.yaml.
type servicesFile struct {
	Tokens []struct {
		Name        string   `yaml:"name"`
		TokenSHA256 string   `yaml:"token_sha256"`
		Scopes      []string `yaml:"scopes"`
		Disabled    bool     `yaml:"disabled"`
		Note        string   `yaml:"note"`
	} `yaml:"tokens"`
}

// ServiceSet is an immutable snapshot of service-tokens.yaml.
type ServiceSet struct {
	byHash map[string]ServiceIdentity
}

// Lookup returns the service identity for a bearer token.
func (s *ServiceSet) Lookup(token string) (ServiceIdentity, bool) {
	if s == nil || token == "" {
		return ServiceIdentity{}, false
	}
	id, ok := s.byHash[HashToken(token)]
	return id, ok
}

// LoadServiceSet reads service-tokens.yaml.
func LoadServiceSet(path string) (*ServiceSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("auth: read service tokens file %s: %w", path, err)
	}
	var f servicesFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("auth: parse service tokens file %s: %w", path, err)
	}
	set := &ServiceSet{byHash: make(map[string]ServiceIdentity, len(f.Tokens))}
	seen := make(map[string]bool, len(f.Tokens))
	for i, t := range f.Tokens {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return nil, fmt.Errorf("auth: service tokens file %s: entry %d has no name", path, i+1)
		}
		if seen[name] {
			return nil, fmt.Errorf("auth: service tokens file %s: duplicate token name %q", path, name)
		}
		seen[name] = true
		hash := strings.ToLower(strings.TrimSpace(t.TokenSHA256))
		if !isSHA256Hex(hash) {
			return nil, fmt.Errorf("auth: service tokens file %s: entry %q: token_sha256 must be 64 hex characters", path, name)
		}
		if t.Disabled {
			continue
		}
		for _, scope := range t.Scopes {
			switch scope {
			case ScopeMetrics, ScopeUsage, ScopeStatus, "*":
			default:
				return nil, fmt.Errorf("auth: service tokens file %s: entry %q: unknown scope %q (want metrics, usage, status, or *)", path, name, scope)
			}
		}
		set.byHash[hash] = ServiceIdentity{Name: name, Scopes: t.Scopes}
	}
	return set, nil
}

// ServiceSource hands out the current service-token set with the same
// mtime-based reload as KeySource.
type ServiceSource struct {
	path string
	// log receives reload errors; see KeySource.SetLogger.
	log Logger

	mu       sync.RWMutex
	set      *ServiceSet
	modTime  time.Time
	size     int64
	lastStat time.Time
	lastErr  string
}

// NewServiceSource loads the file immediately.
func NewServiceSource(path string) (*ServiceSource, error) {
	set, mtime, size, err := loadServicesWithStat(path)
	if err != nil {
		return nil, err
	}
	return &ServiceSource{path: path, set: set, modTime: mtime, size: size}, nil
}

// SetLogger wires in the logger used for reload errors.
func (s *ServiceSource) SetLogger(log Logger) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.log = log
	s.mu.Unlock()
}

// Current returns the active service-token set, reloading on change.
func (s *ServiceSource) Current() *ServiceSet {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	set, modTime, size, lastStat := s.set, s.modTime, s.size, s.lastStat
	s.mu.RUnlock()
	if time.Since(lastStat) < reloadInterval {
		return set
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastStat = time.Now()
	info, err := os.Stat(s.path)
	if err != nil {
		return s.set
	}
	if info.ModTime().Equal(modTime) && info.Size() == size {
		return s.set
	}
	next, mtime, sz, err := loadServicesWithStat(s.path)
	if err != nil {
		if err.Error() != s.lastErr && s.log != nil {
			s.log.Error("auth: service tokens file reload failed; previous tokens stay in force", "path", s.path, "error", err)
		}
		s.lastErr = err.Error()
		return s.set
	}
	s.set, s.modTime, s.size = next, mtime, sz
	return s.set
}

// LastError returns the most recent reload error, for the security report.
func (s *ServiceSource) LastError() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr
}

func loadServicesWithStat(path string) (*ServiceSet, time.Time, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, 0, fmt.Errorf("auth: stat service tokens file %s: %w", path, err)
	}
	set, err := LoadServiceSet(path)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	return set, info.ModTime(), info.Size(), nil
}

// identityKey is the context key for the authenticated proxy caller.
type identityKey struct{}

// WithIdentity returns a context carrying id.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// IdentityFrom returns the authenticated identity, if any.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// serviceKey is the context key for an authenticated machine consumer.
type serviceKey struct{}

// WithServiceIdentity returns a context carrying a service identity.
func WithServiceIdentity(ctx context.Context, id ServiceIdentity) context.Context {
	return context.WithValue(ctx, serviceKey{}, id)
}

// ServiceIdentityFrom returns the authenticated service identity, if any.
func ServiceIdentityFrom(ctx context.Context) (ServiceIdentity, bool) {
	id, ok := ctx.Value(serviceKey{}).(ServiceIdentity)
	return id, ok
}
