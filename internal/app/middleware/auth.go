package middleware

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/adapter/usage"
	"github.com/thushan/olla/internal/logger"
)

// CounterSource is the slice of the usage recorder the auth middleware needs:
// today's running total for a key, for quota enforcement.
type CounterSource interface {
	Today(key string) usage.Counters
}

// AuthOptions configures APIKeyAuth.
type AuthOptions struct {
	// Keys supplies the current key set. Required.
	Keys *auth.KeySource
	// Usage supplies today's per-key counters for quota enforcement. Nil
	// disables token quotas (they then log as unenforced).
	Usage CounterSource
	// Logger receives auth rejections. Nil silences them.
	Logger logger.StyledLogger
	// Realm is the WWW-Authenticate realm. Defaults to "olla".
	Realm string
}

// keyState is the per-key limiter and concurrency semaphore. It is created on
// first use and never removed: the number of keys is small and bounded by the
// keys file, so leaking one entry per retired key is not a concern.
type keyState struct {
	limiter *rate.Limiter
	sem     chan struct{}
}

// APIKeyAuth authenticates inference clients on the proxy API.
//
// Every request under /olla/ must carry a bearer key. The identity is attached
// to the request context for the usage log and for per-model authorization, and
// the key's rate, concurrency and token-day limits are enforced here, before the
// request body is read: an unauthenticated or over-limit caller must not be able
// to make Olla buffer a body.
//
// Requests outside /olla/ pass through untouched; the internal endpoints have
// their own gate.
type APIKeyAuth struct {
	keys  *auth.KeySource
	usage CounterSource
	log   logger.StyledLogger
	realm string

	mu     sync.Mutex
	states map[string]*keyState
}

// NewAPIKeyAuth builds the middleware. Keys must be non-nil.
func NewAPIKeyAuth(opts AuthOptions) *APIKeyAuth {
	realm := opts.Realm
	if realm == "" {
		realm = "olla"
	}
	return &APIKeyAuth{
		keys:   opts.Keys,
		usage:  opts.Usage,
		log:    opts.Logger,
		realm:  realm,
		states: make(map[string]*keyState),
	}
}

// Wrap returns a handler that authenticates /olla/ requests and passes
// everything else through.
func (a *APIKeyAuth) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProxyPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		a.handle(next, w, r)
	})
}

// isProxyPath reports whether p is on the authenticated proxy surface. The
// /olla/ prefix covers /olla/proxy, /olla/{provider}, the unified model views
// and the translator routes, so a new route is authenticated by default.
func isProxyPath(p string) bool {
	return ProxyPathAuthenticated(p)
}

// ProxyPathAuthenticated reports whether APIKeyAuth covers path. Exported so a
// test can assert that every registered /olla/ route is behind the middleware:
// a route added outside the prefix would silently be unauthenticated, and this
// predicate is how that regression gets caught.
func ProxyPathAuthenticated(path string) bool {
	return path == "/olla" || strings.HasPrefix(path, "/olla/")
}

func (a *APIKeyAuth) handle(next http.Handler, w http.ResponseWriter, r *http.Request) {
	// Credentials in a query string end up in access logs, proxy logs and
	// Referer headers. Refuse them outright rather than accepting a leak.
	q := r.URL.Query()
	if hasCredentialQuery(q) {
		a.reject(w, r, http.StatusUnauthorized, "credentials must be sent in the Authorization header, not the query string")
		return
	}

	token := bearerToken(r)
	if token == "" {
		a.reject(w, r, http.StatusUnauthorized, "missing api key")
		return
	}

	set := a.keys.Current()
	id, ok := set.Lookup(token)
	if !ok {
		a.reject(w, r, http.StatusUnauthorized, "invalid api key")
		return
	}

	// Token-per-day quota, checked against the usage recorder's counter. A
	// restart starts the counter at zero, so a quota can under-count for the
	// remainder of the day; the durable record is the usage summary.
	if id.TokensPerDay > 0 && a.usage != nil {
		if used := a.usage.Today(id.Name).Tokens; used >= id.TokensPerDay {
			a.rejectWith(w, r, http.StatusTooManyRequests, "token quota exhausted for today", map[string]any{
				"limit": id.TokensPerDay,
				"used":  used,
			})
			return
		}
	}

	st := a.stateFor(id)

	// Per-key rate limit. The limiter is keyed by the key, not the client IP:
	// behind a gateway every tenant shares one IP, so an IP limit would throttle
	// the whole fleet while letting a single key flood.
	if st.limiter != nil && !st.limiter.Allow() {
		w.Header().Set("Retry-After", "1")
		a.reject(w, r, http.StatusTooManyRequests, "rate limit exceeded for this api key")
		return
	}

	// Per-key concurrency cap. Non-blocking: a caller over its cap is told so
	// immediately instead of queueing behind its own requests.
	if st.sem != nil {
		select {
		case st.sem <- struct{}{}:
			defer func() { <-st.sem }()
		default:
			a.reject(w, r, http.StatusTooManyRequests, "too many concurrent requests for this api key")
			return
		}
	}

	next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
}

// stateFor returns (and lazily builds) the per-key limiter and semaphore.
func (a *APIKeyAuth) stateFor(id auth.Identity) *keyState {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.states[id.Name]; ok {
		return st
	}
	st := &keyState{}
	if id.RequestsPerMinute > 0 {
		// Burst of one minute's quota: a client that idles then bursts is the
		// normal shape for an agent, and a per-second bucket would reject it.
		st.limiter = rate.NewLimiter(rate.Limit(float64(id.RequestsPerMinute)/60.0), id.RequestsPerMinute)
	}
	if id.MaxConcurrent > 0 {
		st.sem = make(chan struct{}, id.MaxConcurrent)
	}
	a.states[id.Name] = st
	return st
}

// bearerToken extracts a bearer token from the Authorization header, falling
// back to X-Api-Key for clients that cannot set Authorization.
func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		const prefix = "bearer "
		if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
			return strings.TrimSpace(h[len(prefix):])
		}
		return ""
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

// credentialQueryParams are the query parameters refused as credential
// carriers. A credential in a URL lands in access logs, proxy logs and Referer
// headers, so the guard covers the common spellings rather than one.
var credentialQueryParams = []string{
	"api_key", "apikey", "api-key", "key", "token", "access_token",
	"auth", "authorization", "bearer", "password",
}

// hasCredentialQuery reports whether the query string carries a credential.
func hasCredentialQuery(q url.Values) bool {
	for _, name := range credentialQueryParams {
		if q.Get(name) != "" {
			return true
		}
	}
	return false
}

// reject writes the OpenAI-shaped error body clients expect and logs the
// rejection with the client IP (never the presented token).
func (a *APIKeyAuth) reject(w http.ResponseWriter, r *http.Request, status int, message string) {
	a.rejectWith(w, r, status, message, nil)
}

func (a *APIKeyAuth) rejectWith(w http.ResponseWriter, r *http.Request, status int, message string, extra map[string]any) {
	if a.log != nil {
		a.log.Warn("api key rejected",
			"status", status,
			"reason", message,
			"path", r.URL.Path,
			"client_ip", clientIP(r))
	}
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+a.realm+`"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	body := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "invalid_request_error",
			"code":    status,
		},
	}
	for k, v := range extra {
		body["error"].(map[string]any)[k] = v
	}
	_ = json.NewEncoder(w).Encode(body)
}

// clientIP returns the TCP peer's address. Proxy headers are deliberately not
// consulted here: this is a rejection log, and a spoofable value would be worse
// than none.
func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		return host[:i]
	}
	return host
}

// RetryAfterSeconds is exported for tests that assert the header shape.
func RetryAfterSeconds(d time.Duration) string {
	return time.Duration(d.Round(time.Second)).String()
}
