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
	loopback := isLoopbackHost(cfg.Server.Host)
	fmt.Fprintf(w, "Olla security report\n")
	fmt.Fprintf(w, "====================\n\n")
	fmt.Fprintf(w, "bind:              %s:%d (%s)\n", cfg.Server.Host, cfg.Server.Port,
		map[bool]string{true: "loopback only", false: "reachable from other hosts"}[loopback])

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
		if !loopback {
			fmt.Fprintf(w, "  verdict:         UNSAFE: a non-loopback bind without auth is an open capacity endpoint\n")
			return 1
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
			fmt.Fprintf(w, "  public:          /internal/health, /internal/ui/login, /version, /internal/metrics%s\n",
				map[bool]string{true: " (service token required)", false: " (OPEN: no service_tokens_file configured)"}[cfg.Auth.ServiceTokensFile != ""])
			if !cfg.Dashboard.Auth.SecureCookie && !loopback {
				fmt.Fprintf(w, "  verdict:         UNSAFE: secure_cookie is false on a non-loopback bind (the session cookie would travel in clear)\n")
			}
		} else {
			fmt.Fprintf(w, "  password login:  DISABLED (network policy only)\n")
			fmt.Fprintf(w, "  verdict:         %s\n",
				map[bool]string{
					true:  "loopback only: acceptable",
					false: "UNSAFE on a public host: the access policy cannot tell internet clients apart; enable dashboard.auth",
				}[loopback])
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
	if loopback {
		fmt.Fprintf(w, "verdict: loopback bind; expose it through a TLS-terminating reverse proxy\n")
		return 0
	}
	fmt.Fprintf(w, "verdict: public bind; every /olla/* request needs a key and the dashboard needs its password\n")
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
