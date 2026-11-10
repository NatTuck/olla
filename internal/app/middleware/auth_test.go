package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/adapter/usage"
)

// fakeCounters is a CounterSource returning fixed per-key totals.
type fakeCounters struct {
	tokens map[string]int64
}

func (f fakeCounters) Today(key string) usage.Counters {
	return usage.Counters{Tokens: f.tokens[key]}
}

// newKeySource writes a keys file and returns a source over it.
func newKeySource(t *testing.T, body string) *auth.KeySource {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	src, err := auth.NewKeySource(path)
	if err != nil {
		t.Fatalf("NewKeySource: %v", err)
	}
	return src
}

// okHandler records the identity it saw and answers 200.
type okHandler struct {
	called bool
	id     auth.Identity
}

func (h *okHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.called = true
	if id, ok := auth.IdentityFrom(r.Context()); ok {
		h.id = id
	}
	w.WriteHeader(http.StatusOK)
}

func TestAPIKeyAuthAcceptsValidKey(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
`)
	h := &okHandler{}
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer good")

	mw.Wrap(h).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !h.called {
		t.Fatalf("status = %d, called = %v, want 200/true", rec.Code, h.called)
	}
	if h.id.Name != "nat" {
		t.Errorf("identity in context = %q, want nat", h.id.Name)
	}
}

func TestAPIKeyAuthRejectsMissingAndInvalid(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
  - name: off
    key_sha256: `+auth.HashToken("disabled")+`
    disabled: true
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})

	for name, token := range map[string]string{
		"missing":  "",
		"wrong":    "bad",
		"disabled": "disabled",
		"empty":    " ",
	} {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		mw.Wrap(h).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		if h.called {
			t.Errorf("%s: handler ran for an unauthenticated request", name)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got == "" {
			t.Errorf("%s: missing WWW-Authenticate header", name)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
	}
}

func TestAPIKeyAuthRejectsQueryStringCredentials(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})
	h := &okHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions?api_key=good", nil)

	mw.Wrap(h).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if h.called {
		t.Error("handler ran for a query-string credential")
	}
}

func TestAPIKeyAuthPassesNonProxyPaths(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})
	for _, path := range []string{"/internal/health", "/internal/status", "/version", "/"} {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		mw.Wrap(h).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !h.called {
			t.Errorf("%s: status = %d, called = %v; non-proxy paths must pass through", path, rec.Code, h.called)
		}
	}
}

func TestAPIKeyAuthXAAPIKeyHeader(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})
	h := &okHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req.Header.Set("X-Api-Key", "good")

	mw.Wrap(h).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !h.called {
		t.Fatalf("status = %d, called = %v, want 200/true", rec.Code, h.called)
	}
}

func TestAPIKeyAuthRateLimit(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
    requests_per_minute: 1
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})

	call := func() int {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer good")
		mw.Wrap(h).ServeHTTP(rec, req)
		return rec.Code
	}

	// Burst is one minute's quota, so the first request passes and the second
	// exhausts it.
	if code := call(); code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
	if code := call(); code != http.StatusTooManyRequests {
		t.Errorf("second request = %d, want 429", code)
	}
}

func TestAPIKeyAuthConcurrencyLimit(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
    max_concurrent: 1
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})

	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	})
	wrapped := mw.Wrap(blocking)

	// Occupy the only slot.
	first := httptest.NewRecorder()
	firstReq := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	firstReq.Header.Set("Authorization", "Bearer good")
	go wrapped.ServeHTTP(first, firstReq)
	<-entered

	// The second request must be refused immediately, not queued.
	second := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	secondReq.Header.Set("Authorization", "Bearer good")
	wrapped.ServeHTTP(second, secondReq)

	close(release)
	if second.Code != http.StatusTooManyRequests {
		t.Errorf("second concurrent request = %d, want 429", second.Code)
	}
}

func TestAPIKeyAuthTokenQuota(t *testing.T) {
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
    tokens_per_day: 100
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src, Usage: fakeCounters{tokens: map[string]int64{"nat": 100}}})

	h := &okHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer good")
	mw.Wrap(h).ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 when the quota is exhausted", rec.Code)
	}
	if h.called {
		t.Error("handler ran after the quota was exhausted")
	}
}

func TestAPIKeyAuthQuotaNotEnforcedWithoutUsage(t *testing.T) {
	// A quota with no recorder to count against must not lock the key out.
	src := newKeySource(t, `
users:
  - name: nat
    key_sha256: `+auth.HashToken("good")+`
    tokens_per_day: 100
`)
	mw := NewAPIKeyAuth(AuthOptions{Keys: src})
	h := &okHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer good")
	mw.Wrap(h).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}
