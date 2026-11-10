package main

import (
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/config"
)

// runSecurityReport prints the effective exposure posture and returns an exit
// code. It answers "is this safe to expose?" without starting the server, so it
// can be run against the real config file on the host that serves it.
func runSecurityReport(cfg *config.Config, w io.Writer) int {
	public := cfg.PubliclyExposed()
	loopback := isLoopbackHost(cfg.Server.Host)
	fmt.Fprintf(w, "Olla security report\n")
	fmt.Fprintf(w, "====================\n\n")
	fmt.Fprintf(w, "bind:              %s:%d (%s)\n", cfg.Server.Host, cfg.Server.Port,
		map[bool]string{true: "loopback only", false: "reachable from other hosts"}[loopback])
	fmt.Fprintf(w, "exposure:          %s\n", map[bool]string{
		true:  "PUBLIC (server.public, non-loopback bind, or a 0.0.0.0/0 access policy)",
		false: "not declared public",
	}[public])

	// Hard unsafe states: fail the report so it can gate a deployment.
	unsafe := false

	// Proxy API auth.
	fmt.Fprintf(w, "\nproxy API (/olla/*)\n")
	if cfg.Auth.Enabled {
		fmt.Fprintf(w, "  auth:            enabled (keys file %s)\n", cfg.Auth.KeysFile)
		if keys, err := auth.LoadKeySet(cfg.Auth.KeysFile); err != nil {
			fmt.Fprintf(w, "  keys:            ERROR: %v\n", err)
			return 1
		} else {
			names := keys.Names()
			fmt.Fprintf(w, "  active keys:     %d (%s)\n", len(names), strings.Join(names, ", "))
			fmt.Fprintf(w, "  unbounded keys:  %s\n", unboundedKeys(cfg, names))
		}
	} else {
		fmt.Fprintf(w, "  auth:            DISABLED\n")
		if public {
			fmt.Fprintf(w, "  verdict:         UNSAFE: a public instance without auth is an open capacity endpoint\n")
			unsafe = true
		}
	}

	// Dashboard and internal endpoints.
	fmt.Fprintf(w, "\ndashboard and /internal/*\n")
	if !cfg.Dashboard.Enabled {
		fmt.Fprintf(w, "  dashboard:       disabled (routes not registered)\n")
	} else {
		fmt.Fprintf(w, "  access policy:   cidrs=%v hosts=%v\n",
			cfg.Dashboard.AccessPolicy.AllowedCIDRs, cfg.Dashboard.AccessPolicy.AllowedHosts)
		if cfg.Dashboard.Auth.Enabled {
			fmt.Fprintf(w, "  password login:  enabled (secure_cookie=%v, ttl=%s, rate_limit=%d/min)\n",
				cfg.Dashboard.Auth.SecureCookie, cfg.Dashboard.Auth.SessionTTL, cfg.Dashboard.Auth.LoginRateLimit)
			fmt.Fprintf(w, "  gated:           /internal/ui/*, /internal/status*, /internal/stats/*, /internal/process\n")
			metricsState := "service token required"
			if cfg.Dashboard.Auth.AllowUnauthenticatedMetrics {
				metricsState = "OPEN (allow_unauthenticated_metrics: true)"
			}
			fmt.Fprintf(w, "  public:          /internal/health, /internal/ui/login, /version, /internal/metrics (%s)\n", metricsState)
			if !cfg.Dashboard.Auth.SecureCookie && public {
				fmt.Fprintf(w, "  verdict:         UNSAFE: secure_cookie is false on a public instance (the session cookie would travel in clear)\n")
				unsafe = true
			}
			if cfg.Dashboard.Auth.AllowUnauthenticatedMetrics && public {
				fmt.Fprintf(w, "  verdict:         UNSAFE: /internal/metrics is open on a public instance (fleet inventory)\n")
				unsafe = true
			}
			if !cfg.Dashboard.Auth.TrustProxyHeaders && public {
				fmt.Fprintf(w, "  note:            trust_proxy_headers is false: the login rate limit is one global bucket behind nginx, so anyone can lock the operator out\n")
			}
		} else {
			fmt.Fprintf(w, "  password login:  DISABLED (network policy only)\n")
			if public {
				fmt.Fprintf(w, "  verdict:         UNSAFE on a public instance: the access policy cannot tell internet clients apart; enable dashboard.auth\n")
				unsafe = true
			}
		}
	}
	fmt.Fprintf(w, "  service tokens:  %s\n", presentOr(cfg.Auth.ServiceTokensFile))

	// Usage log.
	fmt.Fprintf(w, "\nusage log\n")
	if cfg.Usage.Enabled {
		fmt.Fprintf(w, "  enabled:         dir=%s instance=%s retention=%dd\n",
			cfg.Usage.Dir, cfg.Usage.Instance, cfg.Usage.RetentionDays)
	} else {
		fmt.Fprintf(w, "  enabled:         DISABLED (no per-consumer audit trail)\n")
	}

	fmt.Fprintf(w, "\n")
	if unsafe {
		fmt.Fprintf(w, "verdict: UNSAFE - fix the findings above before exposing this instance\n")
		return 1
	}
	if public {
		fmt.Fprintf(w, "verdict: public; every /olla/* request needs a key and the dashboard needs its password\n")
		return 0
	}
	fmt.Fprintf(w, "verdict: not declared public; a loopback bind behind nginx still needs the settings above\n")
	return 0
}

// unboundedKeys lists keys that have no model/provider restriction and no
// quota, which is the shape that turns a leaked key into fleet capacity.
// Detailed limits live in the keys file; this only reports the dangerous case.
func unboundedKeys(cfg *config.Config, names []string) string {
	if len(names) == 0 {
		return "none"
	}
	// The key set does not carry the raw allowlist for the report, so re-read
	// the file through the same loader the server uses and inspect identities.
	keys, err := auth.LoadKeySet(cfg.Auth.KeysFile)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	var unbounded []string
	for _, name := range names {
		id, ok := identityByName(keys, name)
		if !ok {
			continue
		}
		wildcardModels := len(id.AllowedModels) == 0 || (len(id.AllowedModels) == 1 && id.AllowedModels[0] == "*")
		wildcardProviders := len(id.AllowedProviders) == 0 || (len(id.AllowedProviders) == 1 && id.AllowedProviders[0] == "*")
		if wildcardModels && wildcardProviders && id.TokensPerDay == 0 {
			unbounded = append(unbounded, name)
		}
	}
	if len(unbounded) == 0 {
		return "none"
	}
	return strings.Join(unbounded, ", ") + " (no model/provider allowlist and no token quota)"
}

// identityByName finds a key by name. The KeySet is lookup-by-token, so the
// report walks the loaded file's identities through Names and Lookup's inverse:
// re-load and scan is not exposed, so this uses the fact that Names and the
// identities are 1:1 and reads the file once more via Lookup on a synthetic
// token is impossible. Instead the caller passes the names and this re-reads
// through a small helper on the set.
func identityByName(keys *auth.KeySet, name string) (auth.Identity, bool) {
	return keys.Identity(name)
}

// presentOr renders an optional file path for the report.
func presentOr(path string) string {
	if path == "" {
		return "not configured"
	}
	return path
}

// isLoopbackHost reports whether host addresses only the loopback interface.
func isLoopbackHost(host string) bool {
	switch host {
	case "localhost", "":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
