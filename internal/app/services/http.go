package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/thushan/olla/internal/adapter/auth"
	"github.com/thushan/olla/internal/adapter/usage"
	"github.com/thushan/olla/internal/app/handlers"
	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/version"
)

const (
	// defaultReadHeaderTimeout protects the inbound server against Slowloris-style
	// attacks. A legitimate client sends its full header set well within 10 s; slow
	// backends are handled by proxy.ConnectionTimeout which applies much later.
	defaultReadHeaderTimeout = 10 * time.Second

	// minMaxHeaderBytes floors the derived MaxHeaderBytes. A configured value of
	// zero or negative must not be read as "disable the cap" (Go's http.Server
	// treats <=0 as "use the 1 MiB default", which is a reasonable fallback, but
	// a small positive misconfiguration deserves a sane floor rather than
	// crippling every request with oversized-but-legitimate headers).
	minMaxHeaderBytes = 4 * 1024
)

// HTTPService manages the HTTP server lifecycle and route registration. It coordinates
// with other services to ensure the server only starts accepting requests after all
// dependencies are initialised and health checks have completed.
type HTTPService struct {
	config           *config.ServerConfig
	fullConfig       *config.Config
	server           *http.Server
	proxyService     ports.ProxyService
	statsCollector   ports.StatsCollector
	modelRegistry    domain.ModelRegistry
	securityChain    *ports.SecurityChain
	logger           logger.StyledLogger
	application      *handlers.Application
	discoveryService ports.DiscoveryService
	repository       domain.EndpointRepository
	statsService     *StatsService
	proxySvc         *ProxyServiceWrapper
	discoverySvc     *DiscoveryService
	securitySvc      *SecurityService
	// usageRecorder is nil unless usage logging is enabled. It is closed on
	// shutdown so buffered records are flushed.
	usageRecorder usage.Recorder
}

// NewHTTPService creates a new HTTP service
func NewHTTPService(
	config *config.ServerConfig,
	fullConfig *config.Config,
	logger logger.StyledLogger,
) *HTTPService {
	return &HTTPService{
		config:     config,
		fullConfig: fullConfig,
		logger:     logger,
	}
}

// Name returns the service name
func (s *HTTPService) Name() string {
	return "http"
}

// Start initialises and starts the HTTP server
func (s *HTTPService) Start(ctx context.Context) error {
	s.logger.Info("Initialising HTTP service")

	// Resolve service dependencies now that all services are started
	if s.statsService != nil {
		collector, err := s.statsService.GetCollector()
		if err != nil {
			return fmt.Errorf("failed to get stats collector: %w", err)
		}
		s.statsCollector = collector
	}
	if s.proxySvc != nil {
		proxyService, err := s.proxySvc.GetProxyService()
		if err != nil {
			return fmt.Errorf("failed to get proxy service: %w", err)
		}
		s.proxyService = proxyService
	}
	if s.discoverySvc != nil {
		registry, err := s.discoverySvc.GetRegistry()
		if err != nil {
			return fmt.Errorf("failed to get model registry: %w", err)
		}
		s.modelRegistry = registry

		discoveryService, err := s.discoverySvc.GetDiscoveryService()
		if err != nil {
			return fmt.Errorf("failed to get discovery service: %w", err)
		}
		s.discoveryService = discoveryService

		repository, err := s.discoverySvc.GetEndpointRepository()
		if err != nil {
			return fmt.Errorf("failed to get endpoint repository: %w", err)
		}
		s.repository = repository
	}
	if s.securitySvc != nil {
		chain, err := s.securitySvc.GetSecurityChain()
		if err != nil {
			return fmt.Errorf("failed to get security chain: %w", err)
		}
		s.securityChain = chain
	}

	readTimeout := s.config.ReadTimeout
	readHeaderTimeout := s.config.ReadHeaderTimeout
	if readHeaderTimeout == 0 {
		readHeaderTimeout = defaultReadHeaderTimeout
	}
	writeTimeout := s.config.WriteTimeout
	idleTimeout := s.config.IdleTimeout

	app, err := handlers.NewApplication(
		ctx,
		s.fullConfig,
		s.proxyService,
		s.statsCollector,
		s.modelRegistry,
		s.discoveryService,
		s.repository,
		s.securityChain,
		s.logger,
	)
	if err != nil {
		return fmt.Errorf("failed to create application handler: %w", err)
	}
	s.application = app

	// Wire sticky session stats if enabled - proxySvc holds the wrapper.
	if s.proxySvc != nil {
		s.application.SetStickyStatsFn(s.proxySvc.StickyStats)
	}

	// Usage logging: created here so the recorder's lifetime matches the
	// server's, and closed in Stop so buffered records are flushed. A failure to
	// open the usage directory fails startup rather than silently disabling
	// accounting: an operator who enabled it wants to know.
	if s.fullConfig.Usage.Enabled {
		rec, err := usage.New(usage.Options{
			Dir:           s.fullConfig.Usage.Dir,
			Instance:      s.fullConfig.Usage.Instance,
			RetentionDays: s.fullConfig.Usage.RetentionDays,
			FlushInterval: s.fullConfig.Usage.FlushInterval,
			Logger:        s.logger,
		})
		if err != nil {
			return fmt.Errorf("usage logging: %w", err)
		}
		s.usageRecorder = rec
		s.application.SetUsageRecorder(rec)
		if s.fullConfig.Usage.SummarizeOnStart {
			if err := usage.CatchUp(s.fullConfig.Usage.Dir, time.Now(), s.logger); err != nil {
				// Not fatal: the raw files are intact and the next rotation
				// retries the summarise. A hard failure here would take down a
				// server over accounting.
				s.logger.Warn("usage: catch-up summarise failed", "error", err)
			}
		}
		s.logger.Info("Usage logging enabled",
			"dir", s.fullConfig.Usage.Dir,
			"instance", s.fullConfig.Usage.Instance,
			"retention_days", s.fullConfig.Usage.RetentionDays)
	}

	// Wire real security adapters so non-proxy routes get size validation.
	// This is separate from the security chain (which handles proxy routes) so
	// non-proxy routes are protected without requiring full chain enforcement.
	if s.securitySvc != nil {
		if adapters, adapterErr := s.securitySvc.GetAdapters(); adapterErr == nil && adapters != nil {
			s.application.SetSecurityAdapters(adapters)
		}
	}

	s.application.RegisterRoutes()

	// Dashboard password login. Built here because it owns both a route (the
	// login form) and a middleware (the gate over /internal/*), and both must be
	// in place before the mux is wired.
	var sessionAuth *dashboard.SessionAuth
	var serviceTokens *auth.ServiceSource
	if s.fullConfig.Dashboard.Enabled && s.fullConfig.Dashboard.Auth.Enabled {
		if file := s.fullConfig.Dashboard.Auth.SessionSecretFile; file != "" {
			if err := auth.CheckSecretFileMode(file); err != nil {
				return err
			}
		}
		if file := s.fullConfig.Auth.KeysFile; file != "" {
			if err := auth.CheckSecretFileMode(file); err != nil {
				s.logger.Warn("auth: keys file permissions are loose", "error", err)
			}
		}
		built, err := dashboard.NewSessionAuth(s.fullConfig.Dashboard.Auth,
			s.fullConfig.Server.RateLimits.TrustedProxyCIDRsParsed, s.logger, version.Version)
		if err != nil {
			return fmt.Errorf("dashboard auth: %w", err)
		}
		sessionAuth = built
		built.RegisterRoutes(s.application.GetRouteRegistry())

		if path := s.fullConfig.Auth.ServiceTokensFile; path != "" {
			src, err := auth.NewServiceSource(path)
			if err != nil {
				return fmt.Errorf("dashboard auth: %w", err)
			}
			src.SetLogger(s.logger)
			serviceTokens = src
		}
		s.logger.Info("Dashboard password auth enabled",
			"secure_cookie", s.fullConfig.Dashboard.Auth.SecureCookie,
			"session_ttl", s.fullConfig.Dashboard.Auth.SessionTTL,
			"service_tokens", serviceTokens != nil)
	}

	// Wire routes with security middleware
	mux := http.NewServeMux()
	routeRegistry := s.application.GetRouteRegistry()
	securityAdapters := s.application.GetSecurityAdapters()
	routeRegistry.WireUpWithSecurityChain(mux, securityAdapters)

	var root http.Handler = mux

	// API-key auth wraps the mux before CORS so a browser preflight (which
	// rs/cors answers and returns early) is never asked for a key, while every
	// real /olla/* request is authenticated before its body is read.
	if s.fullConfig.Auth.Enabled {
		keys, err := auth.NewKeySource(s.fullConfig.Auth.KeysFile)
		if err != nil {
			return err
		}
		keys.SetLogger(s.logger)
		authMW := middleware.NewAPIKeyAuth(middleware.AuthOptions{
			Keys:   keys,
			Usage:  s.usageRecorder,
			Logger: s.logger,
			Realm:  s.fullConfig.Auth.Realm,
		})
		root = authMW.Wrap(root)
		s.logger.Info("API key authentication enabled",
			"keys", keys.Current().Len(),
			"keys_file", s.fullConfig.Auth.KeysFile)
	}

	root = applyCORS(root, s.fullConfig.Server.Cors)
	if sessionAuth != nil {
		root = sessionAuth.Gate(root, serviceTokens)
	}

	if s.fullConfig.Server.Cors.Enabled {
		s.logger.Info("CORS enabled",
			"allowed_origins", s.fullConfig.Server.Cors.AllowedOrigins,
			"allow_credentials", s.fullConfig.Server.Cors.AllowCredentials)
	}

	addr := s.config.GetAddress()

	ln, err := bindListener(ctx, addr)
	if err != nil {
		return err
	}

	s.server = &http.Server{
		Addr:              addr,
		Handler:           root,
		ReadTimeout:       readTimeout,
		ReadHeaderTimeout: readHeaderTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytesFromConfig(s.fullConfig.Server.RequestLimits.MaxHeaderSize),
	}

	s.logger.Info("HTTP server listening",
		"address", addr,
		"readTimeout", readTimeout,
		"readHeaderTimeout", readHeaderTimeout,
		"writeTimeout", writeTimeout,
		"idleTimeout", idleTimeout)

	go func() {
		if serr := s.server.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			s.logger.Error("HTTP server error", "error", serr)
		}
	}()

	s.logger.Info("Olla started, waiting for requests...", "bind", addr)

	s.printWarnings()
	s.printDashboardURL(addr)
	return nil
}

// printDashboardURL logs a standout line pointing at the admin dashboard once
// the server is otherwise fully up. It runs after printWarnings so it is the
// last thing an operator sees at the bottom of the startup log, mirroring the
// InfoWithStatus "[ OK ]" treatment Stop() already uses for its loudest line.
// Skipped silently if the bind address can't be turned into a URL - this is
// cosmetic, not worth failing startup over.
//
// The line is honest about asset presence: a binary built without `make
// build-web` (e.g. via `go install`) carries only the .gitkeep sentinel, so
// the dashboard route would 503 on every request. Claiming "ready" there
// sends the operator on a dead debugging loop. We log a separate line that
// names the fix instead.
func (s *HTTPService) printDashboardURL(bindAddr string) {
	if !s.fullConfig.Dashboard.Enabled {
		return
	}

	url, ok := dashboardURL(bindAddr)
	if !ok {
		return
	}

	s.logger.Info(dashboardStartupLine(url, dashboard.AssetsBuilt()))
}

// dashboardStartupLine renders the line printDashboardURL emits for a given
// URL and asset-present flag. Split out so the decision is unit-testable
// without standing up a logger.
func dashboardStartupLine(url string, assetsBuilt bool) string {
	if assetsBuilt {
		return fmt.Sprintf("Admin dashboard ready - %s", url)
	}
	return fmt.Sprintf("Admin dashboard at %s (assets not built - run `make build-web` or use a release binary)", url)
}

// dashboardURL derives a clickable dashboard URL from a listener bind address.
// An unspecified host (0.0.0.0, ::, [::], or an empty host) isn't something a
// browser can open, so it's substituted with localhost. IPv6 literals are
// bracketed for a valid URL authority.
func dashboardURL(bindAddr string) (string, bool) {
	host, port, err := net.SplitHostPort(bindAddr)
	if err != nil || port == "" {
		return "", false
	}

	// net.JoinHostPort brackets IPv6 literals itself, so displayHost is left
	// unbracketed here regardless of address family.
	displayHost := host
	if addr, perr := netip.ParseAddr(host); host == "" || (perr == nil && addr.IsUnspecified()) {
		displayHost = "localhost"
	}

	return fmt.Sprintf("http://%s/internal/ui/", net.JoinHostPort(displayHost, port)), true
}

// applyCORS wraps the root handler with CORS as the outermost layer so that
// browser preflight (OPTIONS) requests are answered directly by rs/cors and
// never reach the per-route security chain (rate-limiting, access logging).
// This is correct CORS behaviour: preflights carry no credentials or body and
// never reach a backend, so letting the security chain return 401/403/429 to
// a preflight probe would break legitimate browser clients. Actual GET/POST
// requests pass through rs/cors and then traverse the full security chain as
// normal. Kept as a seam so the enable/disable wiring is testable without
// standing up the full HTTP server.
func applyCORS(handler http.Handler, cfg config.CorsConfig) http.Handler {
	if !cfg.Enabled {
		return handler
	}
	return middleware.NewCORS(cfg).Handler(handler)
}

// bindListener binds a TCP listener on addr synchronously so that any
// port-in-use error surfaces immediately to the caller. Using ListenConfig
// means the listener also respects context cancellation during startup.
func bindListener(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to bind %s: %w", addr, err)
	}
	return ln, nil
}

// maxHeaderBytesFromConfig derives http.Server's MaxHeaderBytes from the
// configured server.request_limits.max_header_size (default 1 MiB; see
// config/config.yaml). A zero or negative value is an unset/invalid config,
// not an instruction to disable the cap, so it falls back to Go's own
// http.DefaultMaxHeaderBytes (1 MiB) rather than leaving MaxHeaderBytes at
// zero, which http.Server would otherwise also read as "use the default" but
// only by accident. A small positive value is floored at minMaxHeaderBytes so
// a misconfiguration cannot cripple every request's headers. No ceiling is
// applied: request_limits is operator-supplied config, not attacker input,
// and Go's header parsing bounds work to the configured limit rather than
// pre-allocating it.
func maxHeaderBytesFromConfig(configured int64) int {
	if configured <= 0 {
		return http.DefaultMaxHeaderBytes
	}
	if configured > math.MaxInt {
		// Only reachable on a 32-bit build with a pathological config value;
		// clamp rather than truncate via a silent int64->int wraparound.
		return math.MaxInt
	}
	v := int(configured)
	if v < minMaxHeaderBytes {
		return minMaxHeaderBytes
	}
	return v
}

func (s *HTTPService) printWarnings() {
	if s.fullConfig.Translators.Anthropic.Inspector.Enabled {
		s.logger.Warn("Anthropic Inspector is ENABLED. DO NOT USE IN PROD.", "more_info", "https://thushan.github.io/olla/notes/anthropic-inspector/")
	}
}

// Stop gracefully shuts down the HTTP server
func (s *HTTPService) Stop(ctx context.Context) error {
	s.logger.Info(" Stopping HTTP server...")
	defer func() {
		s.logger.ResetLine()
		s.logger.InfoWithStatus("Stopping HTTP server", "OK")
	}()

	// After the listener drains, so rejections that arrived during shutdown are counted.
	if s.application != nil {
		defer s.application.FlushRejectLogs()
	}

	// Flush and close the usage log after the server stops accepting requests,
	// so no in-flight request can record into a closed writer.
	if s.usageRecorder != nil {
		if err := s.usageRecorder.Close(); err != nil {
			s.logger.Warn("usage: close failed", "error", err)
		}
	}

	if s.server != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		if err := s.server.Shutdown(shutdownCtx); err != nil {
			s.logger.Error("HTTP server shutdown error", "error", err)
			return err
		}
	}
	return nil
}

// Dependencies returns service dependencies
func (s *HTTPService) Dependencies() []string {
	return []string{"proxy", "security"}
}

// SetStatsService sets the stats service dependency
func (s *HTTPService) SetStatsService(statsService *StatsService) {
	s.statsService = statsService
}

// SetProxyService sets the proxy service dependency
func (s *HTTPService) SetProxyService(proxyService *ProxyServiceWrapper) {
	s.proxySvc = proxyService
}

// SetDiscoveryService sets the discovery service dependency
func (s *HTTPService) SetDiscoveryService(discoveryService *DiscoveryService) {
	s.discoverySvc = discoveryService
}

// SetSecurityService sets the security service dependency
func (s *HTTPService) SetSecurityService(securityService *SecurityService) {
	s.securitySvc = securityService
}

// SetDependencies sets all dependencies at once
func (s *HTTPService) SetDependencies(stats *StatsService, proxy *ProxyServiceWrapper, discovery *DiscoveryService, security *SecurityService) {
	s.statsService = stats
	s.proxySvc = proxy
	s.discoverySvc = discovery
	s.securitySvc = security
}
