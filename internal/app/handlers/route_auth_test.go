package handlers

import (
	"strings"
	"testing"

	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/router"
)

// TestEveryRouteIsGatedOrDeliberatelyPublic is the regression guard for the two
// auth surfaces. It walks the real route table and fails when a route lands
// outside the middleware's coverage, which is exactly how an endpoint becomes
// silently unauthenticated.
//
// The allowlists are the only public routes, and each is public for a stated
// reason:
//   - /internal/health: load balancer and container probes.
//   - /internal/ui/login, /internal/ui/logout: the auth surface itself.
//   - /internal/metrics: Prometheus; open only until auth.service_tokens_file is
//     set, then it needs a metrics-scoped token.
//   - /internal/stats/usage: session or a usage-scoped token (gated by the
//     dashboard gate, listed here because it is not a session-only path).
//   - /version: build info; the session cookie is scoped to /internal so gating
//     it would 401 the operator.
func TestEveryRouteIsGatedOrDeliberatelyPublic(t *testing.T) {
	cfg := config.DefaultConfig()
	log, _, _ := logger.New(&logger.Config{Level: "error", Theme: "default"})
	styled := logger.NewPlainStyledLogger(log)
	app := &Application{
		Config:        cfg,
		logger:        styled,
		routeRegistry: router.NewRouteRegistry(styled),
		throttles:     newThrottleSet(),
	}
	app.RegisterRoutes()

	routes := app.GetRouteRegistry().GetRoutes()
	if len(routes) == 0 {
		t.Fatal("no routes registered; the guard would pass vacuously")
	}

	publicInternal := map[string]bool{
		"/internal/health":      true,
		"/internal/ui/login":    true,
		"/internal/ui/logout":   true,
		"/internal/metrics":     true,
		"/internal/stats/usage": true,
		"/version":              true,
	}

	for path := range routes {
		switch {
		case middleware.ProxyPathAuthenticated(path):
			// Covered by APIKeyAuth. Nothing more to check: the middleware is
			// wired at the mux root and matches on this same prefix.
		case strings.HasPrefix(path, "/internal/"):
			if dashboard.GatedPath(path) || publicInternal[path] {
				continue
			}
			t.Errorf("%s is registered under /internal/ but is neither gated by dashboard auth nor on the public allowlist", path)
		case path == "/version":
			if !publicInternal[path] {
				t.Errorf("%s must be on the public allowlist", path)
			}
		default:
			// Every route must live on a known surface. A new top-level route
			// (/admin, /api, /usage, ...) is exactly how an endpoint becomes
			// reachable without either credential, so it fails here.
			t.Errorf("%s is registered on an unknown surface: it is neither behind API-key auth (/olla/*) nor covered by the dashboard gate (/internal/*, /version)", path)
		}
	}
}

// TestDashboardSubtreeIsGated covers the SPA routes, which are registered with
// trailing-slash patterns the prefix check must still catch.
func TestDashboardSubtreeIsGated(t *testing.T) {
	for _, path := range []string{"/internal/ui/", "/internal/ui", "/internal/ui/assets/index.js"} {
		if !dashboard.GatedPath(path) {
			t.Errorf("%s is not gated", path)
		}
	}
	for _, path := range []string{"/internal/status", "/internal/status/models", "/internal/stats/models", "/internal/process"} {
		if !dashboard.GatedPath(path) {
			t.Errorf("%s is not gated", path)
		}
	}
	for _, path := range []string{"/internal/health", "/internal/metrics", "/version", "/olla/proxy/v1/models"} {
		if dashboard.GatedPath(path) {
			t.Errorf("%s must not be session-gated", path)
		}
	}
}
