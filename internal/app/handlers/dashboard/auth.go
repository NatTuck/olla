package dashboard

import (
	"errors"
	"html/template"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/util"

	"golang.org/x/time/rate"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/router"
)

// errInvalidPasswordHash is returned when dashboard.auth.password_hash is not a
// hash produced by `olla --hash-password`. A plaintext password pasted into that
// field is a config error, not a credential.
var errInvalidPasswordHash = errors.New("dashboard auth: password_hash must be a pbkdf2-sha256 hash (generate one with `olla --hash-password`)")

// Route paths for the login surface.
const (
	LoginRoute   = "/internal/ui/login"
	LogoutRoute  = "/internal/ui/logout"
	loginSubject = "operator"
)

// SessionAuth owns the dashboard's password login: the login page, the session
// cookie, and the gate that protects /internal/* once auth is enabled.
//
// It is deliberately small: one operator password, one signed cookie, no user
// table, no password reset, no roles. The dashboard is read-only, so the gate's
// job is to stop an anonymous visitor reading fleet inventory and usage — not to
// authorise actions.
type SessionAuth struct {
	passwordHash   string
	signer         *auth.SessionSigner
	secureCookie   bool
	loginRateLimit int
	// trustProxy / trustedCIDRs let the login rate limit key on the real client
	// when the request arrives through a trusted reverse proxy.
	trustProxy                  bool
	trustedCIDRs                []*net.IPNet
	allowUnauthenticatedMetrics bool
	log                         logger.StyledLogger
	version                     string

	mu        sync.Mutex
	limiters  map[string]*loginLimiter
	lastSweep time.Time
}

type loginLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewSessionAuth builds the login surface from config. It fails when auth is
// enabled but the password hash or session secret is missing or malformed: a
// half-configured login page is worse than a refused start.
func NewSessionAuth(cfg config.DashboardAuthConfig, trustedCIDRs []*net.IPNet, log logger.StyledLogger, version string) (*SessionAuth, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if !auth.IsPasswordHash(cfg.PasswordHash) {
		return nil, errInvalidPasswordHash
	}
	signer, err := auth.NewSessionSignerFromConfig(cfg.SessionSecret, cfg.SessionSecretFile, cfg.SessionTTL)
	if err != nil {
		return nil, err
	}
	limit := cfg.LoginRateLimit
	if limit <= 0 {
		limit = 5
	}
	return &SessionAuth{
		passwordHash:                cfg.PasswordHash,
		signer:                      signer,
		secureCookie:                cfg.SecureCookie,
		loginRateLimit:              limit,
		trustProxy:                  cfg.TrustProxyHeaders,
		trustedCIDRs:                trustedCIDRs,
		allowUnauthenticatedMetrics: cfg.AllowUnauthenticatedMetrics,
		log:                         log,
		version:                     version,
		limiters:                    make(map[string]*loginLimiter),
	}, nil
}

// RegisterRoutes adds the login and logout handlers. They are registered before
// the SPA's catch-all subtree so ServeMux resolves them first.
func (s *SessionAuth) RegisterRoutes(registry *router.RouteRegistry) {
	if s == nil {
		return
	}
	// The route registry is keyed by path (the mux dispatches by path, not
	// method), so a single handler answers both the form and its submission.
	registry.RegisterWithMethod(LoginRoute, http.HandlerFunc(s.handleLogin), "Dashboard login", "GET")
	registry.RegisterWithMethod(LogoutRoute, http.HandlerFunc(s.handleLogout), "Dashboard logout", "POST")
}

// Gate wraps the mux. Requests outside the gated surfaces pass through
// untouched; the login page and the health endpoint stay reachable; a machine
// token is accepted where one is configured.
//
// When serviceTokens is nil, /internal/metrics stays open so an existing
// Prometheus scrape is not broken by enabling the dashboard password. Configure
// auth.service_tokens_file to close it.
func (s *SessionAuth) Gate(next http.Handler, serviceTokens *auth.ServiceSource) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Always reachable: health probes, and the login surface itself.
		if path == "/internal/health" || path == LoginRoute || path == LogoutRoute {
			next.ServeHTTP(w, r)
			return
		}

		// Machine surfaces: a service token, or a session for a human.
		if path == "/internal/metrics" {
			// Metrics carry the fleet inventory (endpoint names, health, per-model
			// counts). They are open only when the operator opts out explicitly, or
			// when there is no service-token file at all and the opt-out is set.
			if s.allowUnauthenticatedMetrics {
				next.ServeHTTP(w, r)
				return
			}
			if serviceTokens != nil && (s.hasServiceScope(r, serviceTokens, auth.ScopeMetrics) || s.hasSession(r)) {
				next.ServeHTTP(w, r)
				return
			}
			s.deny(w, r, "a service token with the metrics scope is required")
			return
		}
		if path == "/internal/stats/usage" {
			if s.hasServiceScope(r, serviceTokens, auth.ScopeUsage) || s.hasSession(r) {
				next.ServeHTTP(w, r)
				return
			}
			s.deny(w, r, "a session or a service token with the usage scope is required")
			return
		}

		if !isGatedPath(path) {
			next.ServeHTTP(w, r)
			return
		}
		if s.hasSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		// A status-scoped machine token may read the status and stats views (but
		// not the dashboard UI, which is a browser surface, and not usage, which
		// has its own scope).
		if strings.HasPrefix(path, "/internal/status") || (strings.HasPrefix(path, "/internal/stats/") && path != "/internal/stats/usage") {
			if s.hasServiceScope(r, serviceTokens, auth.ScopeStatus) {
				next.ServeHTTP(w, r)
				return
			}
		}
		s.deny(w, r, "sign in to view this page")
	})
}

// isGatedPath reports whether path needs a session: the dashboard, the internal
// status/stats views, and the process view. /version is deliberately left open:
// the session cookie is scoped to /internal, so a browser would never send it to
// /version and gating it would 401 the operator. It exposes only build info.
func isGatedPath(path string) bool { return GatedPath(path) }

// GatedPath reports whether path requires a session once dashboard auth is on.
// Exported so a test can assert the real route table: a new /internal/ route
// must either be gated here or be on the deliberate public allowlist.
func GatedPath(path string) bool {
	switch {
	case path == "/internal/ui" || strings.HasPrefix(path, "/internal/ui/"):
		return true
	case strings.HasPrefix(path, "/internal/status"):
		return true
	case strings.HasPrefix(path, "/internal/stats/"):
		return true
	case path == "/internal/process":
		return true
	}
	return false
}

// hasSession reports whether the request carries a valid session cookie.
func (s *SessionAuth) hasSession(r *http.Request) bool {
	c, err := r.Cookie(s.cookieName())
	if err != nil {
		return false
	}
	_, ok := s.signer.Verify(c.Value)
	return ok
}

// hasServiceScope reports whether the request carries a service token with scope.
func (s *SessionAuth) hasServiceScope(r *http.Request, source *auth.ServiceSource, scope string) bool {
	if source == nil {
		return false
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	id, ok := source.Current().Lookup(token)
	return ok && id.HasScope(scope)
}

// deny answers an unauthenticated request. Browser navigation (the dashboard)
// gets a redirect to the login page carrying the original path; API callers get
// JSON so the SPA can distinguish "logged out" from an error.
func (s *SessionAuth) deny(w http.ResponseWriter, r *http.Request, reason string) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/internal/ui") {
		target := LoginRoute
		if next := nextAfterLogin(r.URL.Path); next != "" {
			target += "?next=" + urlQueryEscape(next)
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":{"message":"` + reason + `","type":"unauthorized","code":401}}`))
}

// nextAfterLogin returns the path to return to after signing in, or "" when
// there is nothing worth carrying. The dashboard is a hash-routed SPA, so the
// only server-visible paths are the root (no next needed) and its static assets
// (returning to an asset after login is nonsense); a future real sub-path does
// get carried.
func nextAfterLogin(path string) string {
	switch path {
	case "", "/internal/ui", "/internal/ui/":
		return ""
	}
	// A final segment with a dot is an asset, not a page.
	last := path[strings.LastIndex(path, "/")+1:]
	if strings.Contains(last, ".") {
		return ""
	}
	return path
}

// cookieName picks the hardened __Host- name when the cookie is Secure.
func (s *SessionAuth) cookieName() string {
	if s.secureCookie {
		return auth.SecureSessionCookieName
	}
	return auth.SessionCookieName
}

// setSessionCookie issues a fresh session for the operator.
func (s *SessionAuth) setSessionCookie(w http.ResponseWriter) error {
	value, err := s.signer.Issue(loginSubject)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName(),
		Value:    value,
		Path:     auth.SessionCookiePath,
		MaxAge:   int(s.signer.TTL().Seconds()),
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
	return nil
}

// clearSessionCookie expires the session cookie.
func (s *SessionAuth) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName(),
		Value:    "",
		Path:     auth.SessionCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
}

// allowAttempt applies the per-IP login rate limit. It runs before the password
// derivation, so a flood cannot use the 600k-iteration KDF as a CPU amplifier.
func (s *SessionAuth) allowAttempt(ip string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	// Bound the map: sweep entries idle for 10 minutes when it grows past 1024.
	if len(s.limiters) > 1024 && now.Sub(s.lastSweep) > time.Minute {
		for k, l := range s.limiters {
			if now.Sub(l.lastSeen) > 10*time.Minute {
				delete(s.limiters, k)
			}
		}
		s.lastSweep = now
	}

	l, ok := s.limiters[ip]
	if !ok {
		l = &loginLimiter{limiter: rate.NewLimiter(rate.Limit(float64(s.loginRateLimit)/60.0), s.loginRateLimit)}
		s.limiters[ip] = l
	}
	l.lastSeen = now
	return l.limiter.Allow()
}

// sameOrigin rejects a state-changing request whose Origin/Referer names another
// host. SameSite=Strict already blocks cross-site form posts in a modern browser;
// this is the belt to that braces, and it deliberately allows a request with
// neither header (curl, a health check) rather than breaking scripting.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}
	if origin == "" || strings.EqualFold(strings.TrimSpace(origin), "null") {
		// No usable origin: a script (curl, a health check), or a browser that
		// reports an opaque origin ("null") for its own form post - privacy
		// hardening and some extensions do that. Fall back to Sec-Fetch-Site,
		// which the browser sets and a page cannot forge.
		return fetchSiteAllows(r)
	}
	host := originHost(origin)
	if host == "" {
		return true
	}
	// Compare hostnames, ignoring an explicit port. A browser may send
	// "https://host:443" while the Host header has no port (or vice versa), and a
	// literal comparison rejects the operator's own login. The question this
	// answers is "is this form post from a page on our host"; an attacker cannot
	// serve a page on another port of our host, so the port adds nothing.
	return strings.EqualFold(hostOnly(host), hostOnly(r.Host))
}

// fetchSiteAllows is the fallback when the Origin header is absent or opaque.
// Sec-Fetch-Site is set by the browser itself ("same-origin" for our own form
// post, "cross-site" for an attacker's page), so it is a stronger signal than a
// missing or null Origin. An absent header (curl) is allowed: a non-browser
// client that has the password is not a CSRF concern.
func fetchSiteAllows(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
	case "", "same-origin", "none":
		return true
	default:
		return false
	}
}

// hostOnly strips a :port suffix (and IPv6 brackets) from a host[:port] value.
func hostOnly(value string) string {
	if h, _, err := net.SplitHostPort(value); err == nil {
		return h
	}
	if len(value) >= 2 && value[0] == '[' && value[len(value)-1] == ']' {
		return value[1 : len(value)-1]
	}
	return value
}

// originHost extracts the host[:port] from an Origin/Referer value.
func originHost(value string) string {
	if i := strings.Index(value, "://"); i >= 0 {
		value = value[i+3:]
	}
	if i := strings.IndexAny(value, "/?#"); i >= 0 {
		value = value[:i]
	}
	return value
}

// bearerToken extracts a bearer token from the Authorization header.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

// clientIP returns the address the login rate limit keys on. Proxy headers are
// only consulted when the operator opted in and the TCP peer is a trusted proxy;
// otherwise the peer's address is used. Behind nginx without the opt-in every
// internet client shares one bucket, so six wrong passwords lock the operator
// out - that is why the opt-in exists.
func (s *SessionAuth) clientIP(r *http.Request) string {
	return util.GetClientIP(r, s.trustProxy, s.trustedCIDRs)
}

// urlQueryEscape escapes a value for a query string without importing net/url
// at every call site.
func urlQueryEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '~', r == '/':
			b.WriteRune(r)
		default:
			b.WriteString("%")
			const hex = "0123456789ABCDEF"
			b.WriteByte(hex[byte(r)>>4])
			b.WriteByte(hex[byte(r)&0x0F])
		}
	}
	return b.String()
}

// safeNext returns a redirect target that is a local dashboard path, or "".
// Rejecting anything else closes the open-redirect hole a login form invites.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/internal/ui") {
		return ""
	}
	// "//host" and "/\host" are protocol-relative redirects to another origin.
	if strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return ""
	}
	return next
}

// loginPage is the server-rendered login form. It is deliberately dependency
// free (inline CSS, no JS, no SPA assets) so it renders even when the dashboard
// bundle was never built.
var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Olla — sign in</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; margin: 0;
         min-height: 100vh; display: grid; place-items: center; background: #0f1115; color: #e6e8ee; }
  main { width: min(22rem, calc(100vw - 3rem)); padding: 2rem; border-radius: 12px;
         background: #171a21; border: 1px solid #262b36; }
  h1 { font-size: 1.15rem; margin: 0 0 .25rem; }
  p.sub { margin: 0 0 1.5rem; color: #9aa3b2; font-size: .85rem; }
  label { display: block; font-size: .8rem; text-transform: uppercase; letter-spacing: .04em;
          color: #9aa3b2; margin-bottom: .35rem; }
  input[type=password] { width: 100%; box-sizing: border-box; padding: .6rem .7rem; border-radius: 8px;
          border: 1px solid #2d3442; background: #0f1115; color: inherit; font: inherit; }
  button { margin-top: 1.1rem; width: 100%; padding: .6rem; border-radius: 8px; border: 0;
           background: #3b82f6; color: #fff; font: inherit; font-weight: 600; cursor: pointer; }
  .err { margin: 0 0 1rem; padding: .55rem .7rem; border-radius: 8px; font-size: .85rem;
         background: #3a1d1d; border: 1px solid #5b2a2a; color: #f3b4b4; }
  footer { margin-top: 1.5rem; font-size: .75rem; color: #6b7382; text-align: center; }
</style>
</head>
<body>
<main>
  <h1>Olla</h1>
  <p class="sub">Operator dashboard{{if .Version}} · {{.Version}}{{end}}</p>
  {{if .Error}}<p class="err">{{.Error}}</p>{{end}}
  <form method="post" action="{{.Action}}">
    <input type="hidden" name="next" value="{{.Next}}">
    <label for="password">Password</label>
    <input id="password" name="password" type="password" autocomplete="current-password" autofocus required>
    <button type="submit">Sign in</button>
  </form>
  <footer>Read-only fleet overview and usage</footer>
</main>
</body>
</html>
`))

// loginPageData is the template's data.
type loginPageData struct {
	Action  string
	Next    string
	Error   string
	Version string
}

// handleLogin dispatches the login path: GET renders the form, POST verifies it.
func (s *SessionAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleLoginPage(w, r)
	case http.MethodPost:
		s.handleLoginSubmit(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleLoginPage renders the form.
func (s *SessionAuth) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.renderLogin(w, r, http.StatusOK, "")
}

// renderLogin writes the login page with the given status and error.
func (s *SessionAuth) renderLogin(w http.ResponseWriter, r *http.Request, status int, message string) {
	next := safeNext(r.URL.Query().Get("next"))
	if next == "" {
		next = safeNext(r.FormValue("next"))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = loginPage.Execute(w, loginPageData{
		Action:  LoginRoute,
		Next:    next,
		Error:   message,
		Version: s.version,
	})
}

// handleLoginSubmit verifies the password and issues a session.
func (s *SessionAuth) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		if s.log != nil {
			origin := r.Header.Get("Origin")
			if origin == "" {
				origin = r.Header.Get("Referer")
			}
			// Log what was compared: without it a rejected login is an
			// undiagnosable "cross-origin" page.
			s.log.Warn("dashboard auth: cross-origin sign-in rejected",
				"origin", origin,
				"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"),
				"host", r.Host, "client_ip", s.clientIP(r))
		}
		s.renderLogin(w, r, http.StatusForbidden, "cross-origin sign-in is not allowed")
		return
	}
	if !s.allowAttempt(s.clientIP(r)) {
		s.renderLogin(w, r, http.StatusTooManyRequests, "too many attempts; try again in a minute")
		return
	}
	// Bound the form body: the only field is a password.
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, http.StatusBadRequest, "could not read the form")
		return
	}
	ok, err := auth.VerifyPassword(s.passwordHash, r.FormValue("password"))
	if err != nil {
		// A malformed configured hash: log it, tell the visitor nothing.
		if s.log != nil {
			s.log.Error("dashboard auth: configured password hash is invalid", "error", err)
		}
		s.renderLogin(w, r, http.StatusInternalServerError, "sign-in is misconfigured")
		return
	}
	if !ok {
		if s.log != nil {
			s.log.Warn("dashboard auth: failed sign-in", "client_ip", s.clientIP(r))
		}
		s.renderLogin(w, r, http.StatusUnauthorized, "invalid password")
		return
	}
	if err := s.setSessionCookie(w); err != nil {
		if s.log != nil {
			s.log.Error("dashboard auth: could not issue session", "error", err)
		}
		s.renderLogin(w, r, http.StatusInternalServerError, "could not start a session")
		return
	}
	if s.log != nil {
		s.log.Info("dashboard auth: operator signed in", "client_ip", s.clientIP(r))
	}
	target := safeNext(r.FormValue("next"))
	if target == "" {
		target = "/internal/ui/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// handleLogout clears the session cookie.
func (s *SessionAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	// The route registry is keyed by path (the mux does not filter methods), so
	// without this a cross-site <img src=".../internal/ui/logout"> would sign the
	// operator out.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin sign-out is not allowed", http.StatusForbidden)
		return
	}
	s.clearSessionCookie(w)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, LoginRoute, http.StatusFound)
}
