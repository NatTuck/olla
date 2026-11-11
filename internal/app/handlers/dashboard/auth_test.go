package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/config"
)

// testPassword is hashed once per test binary: PBKDF2 at 600k iterations is
// deliberately slow, so hashing per test would make this suite crawl.
var testPasswordHash = mustHash("hunter2")

func mustHash(pw string) string {
	h, err := auth.HashPassword(pw)
	if err != nil {
		panic(err)
	}
	return h
}

// newTestSessionAuth builds a SessionAuth with a fixed secret and no logger.
func newTestSessionAuth(t *testing.T) *SessionAuth {
	t.Helper()
	s, err := NewSessionAuth(config.DashboardAuthConfig{
		Enabled:        true,
		PasswordHash:   testPasswordHash,
		SessionSecret:  strings.Repeat("k", 32),
		SessionTTL:     time.Hour,
		SecureCookie:   false, // httptest is plain HTTP
		LoginRateLimit: 5,
	}, nil, nil, "test")
	if err != nil {
		t.Fatalf("NewSessionAuth: %v", err)
	}
	return s
}

// okHandler answers 200 and records that it ran.
type okHandler struct{ called bool }

func (h *okHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.called = true
	w.WriteHeader(http.StatusOK)
}

func TestNewSessionAuthRejectsBadConfig(t *testing.T) {
	base := config.DashboardAuthConfig{
		Enabled:       true,
		PasswordHash:  testPasswordHash,
		SessionSecret: strings.Repeat("k", 32),
	}
	cases := map[string]func(*config.DashboardAuthConfig){
		"plaintext password hash": func(c *config.DashboardAuthConfig) { c.PasswordHash = "hunter2" },
		"short secret":            func(c *config.DashboardAuthConfig) { c.SessionSecret = "short" },
		"no secret":               func(c *config.DashboardAuthConfig) { c.SessionSecret = "" },
	}
	for name, mutate := range cases {
		cfg := base
		mutate(&cfg)
		if _, err := NewSessionAuth(cfg, nil, nil, "test"); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if s, err := NewSessionAuth(config.DashboardAuthConfig{Enabled: false}, nil, nil, "test"); err != nil || s != nil {
		t.Errorf("disabled auth = %v, %v; want nil, nil", s, err)
	}
}

func TestGatePassesThroughUngatedPaths(t *testing.T) {
	s := newTestSessionAuth(t)
	for _, path := range []string{"/internal/health", "/olla/proxy/v1/models", "/"} {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		s.Gate(h, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if !h.called || rec.Code != http.StatusOK {
			t.Errorf("%s: called=%v status=%d; must pass through", path, h.called, rec.Code)
		}
	}
}

func TestGateRedirectsBrowserToLogin(t *testing.T) {
	s := newTestSessionAuth(t)
	h := &okHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/ui/", nil)
	s.Gate(h, nil).ServeHTTP(rec, req)

	if h.called {
		t.Fatal("dashboard served without a session")
	}
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != LoginRoute {
		t.Errorf("Location = %q, want %q", loc, LoginRoute)
	}
}

func TestGateRedirectCarriesNext(t *testing.T) {
	s := newTestSessionAuth(t)
	cases := map[string]string{
		"/internal/ui/":            LoginRoute, // root: nothing to return to
		"/internal/ui":             LoginRoute,
		"/internal/ui/assets/x.js": LoginRoute,                              // an asset is not a page
		"/internal/ui/usage":       LoginRoute + "?next=/internal/ui/usage", // a real page is carried
	}
	for path, want := range cases {
		rec := httptest.NewRecorder()
		s.Gate(&okHandler{}, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if loc := rec.Header().Get("Location"); loc != want {
			t.Errorf("%s: Location = %q, want %q", path, loc, want)
		}
	}
}

func TestGateRejectsAPIWithoutSession(t *testing.T) {
	s := newTestSessionAuth(t)
	for _, path := range []string{"/internal/status", "/internal/status/models", "/internal/stats/models", "/internal/process"} {
		rec := httptest.NewRecorder()
		s.Gate(&okHandler{}, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("%s: content type = %q, want JSON", path, ct)
		}
	}
}

func TestGateAllowsValidSession(t *testing.T) {
	s := newTestSessionAuth(t)
	value, err := s.signer.Issue(loginSubject)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	for _, path := range []string{"/internal/ui/", "/internal/status"} {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: s.cookieName(), Value: value})
		s.Gate(h, nil).ServeHTTP(rec, req)
		if !h.called || rec.Code != http.StatusOK {
			t.Errorf("%s: called=%v status=%d, want served", path, h.called, rec.Code)
		}
	}
}

func TestGateRejectsForgedSession(t *testing.T) {
	s := newTestSessionAuth(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/status", nil)
	req.AddCookie(&http.Cookie{Name: s.cookieName(), Value: "forged.value"})
	s.Gate(&okHandler{}, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestGateMetricsRequiresTokenByDefault(t *testing.T) {
	// Metrics carry the fleet inventory, so on a public instance they are closed
	// unless the operator explicitly opts out.
	s := newTestSessionAuth(t)
	h := &okHandler{}
	rec := httptest.NewRecorder()
	s.Gate(h, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/metrics", nil))
	if h.called || rec.Code != http.StatusUnauthorized {
		t.Errorf("metrics without a token = %d/%v, want 401/false", rec.Code, h.called)
	}
}

func TestGateMetricsOptOut(t *testing.T) {
	s := newTestSessionAuth(t)
	s.allowUnauthenticatedMetrics = true
	h := &okHandler{}
	rec := httptest.NewRecorder()
	s.Gate(h, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/metrics", nil))
	if !h.called {
		t.Error("allow_unauthenticated_metrics did not open metrics")
	}
}

func TestGateServiceTokenScopes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	if err := os.WriteFile(path, []byte(`
tokens:
  - name: prometheus
    token_sha256: `+auth.HashToken("scrape")+`
    scopes: [metrics]
  - name: usage-reader
    token_sha256: `+auth.HashToken("usage")+`
    scopes: [usage]
`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	src, err := auth.NewServiceSource(path)
	if err != nil {
		t.Fatalf("NewServiceSource: %v", err)
	}
	s := newTestSessionAuth(t)

	call := func(path, token string) (int, bool) {
		h := &okHandler{}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		s.Gate(h, src).ServeHTTP(rec, req)
		return rec.Code, h.called
	}

	if code, called := call("/internal/metrics", "scrape"); code != http.StatusOK || !called {
		t.Errorf("metrics with a metrics token = %d/%v, want 200/true", code, called)
	}
	if code, called := call("/internal/metrics", "usage"); code != http.StatusUnauthorized || called {
		t.Errorf("metrics with a usage token = %d/%v, want 401/false", code, called)
	}
	if code, called := call("/internal/stats/usage", "usage"); code != http.StatusOK || !called {
		t.Errorf("usage with a usage token = %d/%v, want 200/true", code, called)
	}
	if code, called := call("/internal/metrics", ""); code != http.StatusUnauthorized || called {
		t.Errorf("metrics with no token = %d/%v, want 401/false", code, called)
	}
}

func TestLoginFlow(t *testing.T) {
	s := newTestSessionAuth(t)

	// Wrong password: 401 page, no cookie.
	rec := httptest.NewRecorder()
	form := url.Values{"password": {"wrong"}, "next": {"/internal/ui/"}}
	req := httptest.NewRequest(http.MethodPost, LoginRoute, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.handleLoginSubmit(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password status = %d, want 401", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("a session cookie was issued for a wrong password")
	}
	if !strings.Contains(rec.Body.String(), "invalid password") {
		t.Errorf("error message missing from the page: %s", rec.Body.String())
	}

	// Correct password: 302 to next, hardened cookie.
	rec = httptest.NewRecorder()
	form = url.Values{"password": {"hunter2"}, "next": {"/internal/ui/"}}
	req = httptest.NewRequest(http.MethodPost, LoginRoute, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.handleLoginSubmit(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("correct password status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/internal/ui/" {
		t.Errorf("Location = %q", loc)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Errorf("cookie flags are wrong: %+v (Path must be / so a __Host- cookie is accepted)", c)
	}
	if c.Secure {
		t.Error("Secure was set on a plain-HTTP test cookie")
	}

	// The issued cookie satisfies the gate.
	h := &okHandler{}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/internal/status", nil)
	req.AddCookie(c)
	s.Gate(h, nil).ServeHTTP(rec, req)
	if !h.called || rec.Code != http.StatusOK {
		t.Errorf("session cookie did not pass the gate: %d/%v", rec.Code, h.called)
	}
}

func TestLoginRejectsCrossOrigin(t *testing.T) {
	s := newTestSessionAuth(t)
	rec := httptest.NewRecorder()
	form := url.Values{"password": {"hunter2"}}
	req := httptest.NewRequest(http.MethodPost, LoginRoute, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	s.handleLoginSubmit(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("a session cookie was issued for a cross-origin post")
	}
}

func TestLoginRateLimit(t *testing.T) {
	s := newTestSessionAuth(t)
	s.loginRateLimit = 2
	attempt := func() int {
		rec := httptest.NewRecorder()
		form := url.Values{"password": {"wrong"}}
		req := httptest.NewRequest(http.MethodPost, LoginRoute, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.handleLoginSubmit(rec, req)
		return rec.Code
	}
	if code := attempt(); code != http.StatusUnauthorized {
		t.Fatalf("first attempt = %d, want 401", code)
	}
	if code := attempt(); code != http.StatusUnauthorized {
		t.Fatalf("second attempt = %d, want 401", code)
	}
	if code := attempt(); code != http.StatusTooManyRequests {
		t.Errorf("third attempt = %d, want 429", code)
	}
}

func TestLoginOpenRedirectRejected(t *testing.T) {
	s := newTestSessionAuth(t)
	for _, next := range []string{"//evil.example/x", "https://evil.example", "/\\evil.example"} {
		rec := httptest.NewRecorder()
		form := url.Values{"password": {"hunter2"}, "next": {next}}
		req := httptest.NewRequest(http.MethodPost, LoginRoute, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.handleLoginSubmit(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("next=%q status = %d", next, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/internal/ui/" {
			t.Errorf("next=%q redirected to %q; want the dashboard", next, loc)
		}
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"/internal/ui/":        "/internal/ui/",
		"/internal/ui#models":  "/internal/ui#models",
		"":                     "",
		"//evil.example":       "",
		"/\\evil.example":      "",
		"https://evil.example": "",
		"/olla/proxy/":         "",
		"/internal/status":     "",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	mk := func(host, origin, referer string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, LoginRoute, nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		return r
	}

	// Allowed: nothing to compare (curl), same host, same host with an explicit
	// default port on either side, a case difference, a referer fallback, and an
	// IPv6 literal.
	allowed := []struct{ name, host, origin, referer string }{
		{"no headers", "olla.example.net", "", ""},
		{"same host", "olla.example.net", "https://olla.example.net", ""},
		{"origin carries :443", "olla.example.net", "https://olla.example.net:443", ""},
		{"host carries :443", "olla.example.net:443", "https://olla.example.net", ""},
		{"origin carries :80 over http", "olla.example.net", "http://olla.example.net:80", ""},
		{"case difference", "olla.example.net", "https://OLLA.Example.NET", ""},
		{"referer fallback", "olla.example.net", "", "https://olla.example.net/internal/ui/login"},
		{"ipv6 literal", "[::1]:40114", "http://[::1]:40114", ""},
	}
	for _, c := range allowed {
		if !sameOrigin(mk(c.host, c.origin, c.referer)) {
			t.Errorf("%s: rejected (host=%q origin=%q referer=%q)", c.name, c.host, c.origin, c.referer)
		}
	}

	// Rejected: a genuinely different host, a host that merely ends with ours, and
	// a cross-origin referer.
	denied := []struct{ name, host, origin, referer string }{
		{"different host", "olla.example.net", "https://evil.example", ""},
		{"suffix trick", "olla.example.net", "https://notolla.example.net", ""},
		{"prefix trick", "olla.example.net", "https://olla.example.net.evil.example", ""},
		{"cross-origin referer", "olla.example.net", "", "https://evil.example/login"},
	}
	for _, c := range denied {
		if sameOrigin(mk(c.host, c.origin, c.referer)) {
			t.Errorf("%s: allowed (host=%q origin=%q referer=%q)", c.name, c.host, c.origin, c.referer)
		}
	}
}

func TestHostOnly(t *testing.T) {
	cases := map[string]string{
		"olla.example.net":     "olla.example.net",
		"olla.example.net:443": "olla.example.net",
		"127.0.0.1:40114":      "127.0.0.1",
		"[::1]:40114":          "::1",
		"[::1]":                "::1",
	}
	for in, want := range cases {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogoutClearsCookie(t *testing.T) {
	s := newTestSessionAuth(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, LogoutRoute, nil)
	s.handleLogout(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge >= 0 {
		t.Fatalf("expected one expiring cookie, got %+v", cookies)
	}
	if loc := rec.Header().Get("Location"); loc != LoginRoute {
		t.Errorf("Location = %q, want %q", loc, LoginRoute)
	}
}

func TestLoginPageRenders(t *testing.T) {
	s := newTestSessionAuth(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, LoginRoute+"?next=/internal/ui/", nil)
	s.handleLoginPage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`name="password"`, `method="post"`, `value="/internal/ui/"`, "Sign in"} {
		if !strings.Contains(body, want) {
			t.Errorf("login page missing %q", want)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("CSP = %q, want form-action 'self'", csp)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestSameOriginNullOrigin(t *testing.T) {
	// Some browsers (privacy hardening, extensions) report an opaque origin for
	// their own form post. Sec-Fetch-Site decides, and it is browser-set.
	mk := func(origin, fetchSite string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, LoginRoute, nil)
		r.Host = "olla.example.net"
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if fetchSite != "" {
			r.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		return r
	}

	allowed := [][2]string{
		{"null", "same-origin"},
		{"NULL", "same-origin"},
		{"null", "none"},
		{"null", ""}, // no Sec-Fetch-Site: a non-browser client, allowed
		{"", "same-origin"},
	}
	for _, c := range allowed {
		if !sameOrigin(mk(c[0], c[1])) {
			t.Errorf("origin=%q sec-fetch-site=%q should be allowed", c[0], c[1])
		}
	}

	denied := [][2]string{
		{"null", "cross-site"},
		{"null", "same-site"},
		{"", "cross-site"},
	}
	for _, c := range denied {
		if sameOrigin(mk(c[0], c[1])) {
			t.Errorf("origin=%q sec-fetch-site=%q should be rejected", c[0], c[1])
		}
	}
}
