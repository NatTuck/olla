package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// Config holds all configuration for the application
type Config struct {

	// ModelAliases maps a virtual model name (alias) to a list of actual model names
	// that backends may know. When a request arrives with an alias model name, olla
	// resolves it to all configured actual model names, finds endpoints that serve any
	// of them, and rewrites the model name in the request to match the selected backend.
	// A target prefixed with a configured endpoint name and a slash pins routing to that
	// one backend; the rest of the target is the model name it knows.
	// Example:
	//   model_aliases:
	//     gpt-oss-120b:
	//       - gpt-oss:120b
	//       - gpt-oss-120b-MLX
	//       - gguf_gpt_oss_120b.gguf
	//     fast-flash:
	//       - typhon-8002/fast-flash   # only the endpoint named typhon-8002
	ModelAliases  map[string][]string `yaml:"model_aliases,omitempty"`
	Logging       LoggingConfig       `yaml:"logging"`
	Filename      string              `yaml:"-"`
	UnknownKeys   []UnknownKey        `yaml:"-"` // keys in the file that nothing reads
	Dashboard     DashboardConfig     `yaml:"dashboard"`
	Auth          InboundAuthConfig   `yaml:"auth"`
	Usage         UsageConfig         `yaml:"usage"`
	Translators   TranslatorsConfig   `yaml:"translators"`
	ModelRegistry ModelRegistryConfig `yaml:"model_registry"`
	Discovery     DiscoveryConfig     `yaml:"discovery"`
	Server        ServerConfig        `yaml:"server"`
	Proxy         ProxyConfig         `yaml:"proxy"`
	Engineering   EngineeringConfig   `yaml:"engineering"`
}

// InboundAuthConfig controls inbound authentication for the proxy API. (The
// per-endpoint outbound credentials live in AuthConfig under each endpoint.)
//
// When enabled, every /olla/* request must carry a bearer key from keys_file;
// the identity (name, model/provider allowlist, rate/concurrency/token limits)
// comes from that file, which is reloaded on change. Service tokens
// (service_tokens_file) authenticate machines against the internal endpoints.
//
// Enabled is false by default, which is only safe for a loopback bind; Validate
// refuses a non-loopback bind without auth.
type InboundAuthConfig struct {
	// Enabled turns on API-key authentication for /olla/*.
	Enabled bool `yaml:"enabled"`

	// KeysFile is the users/keys YAML (see docs/content/configuration/auth.md).
	// Required when Enabled.
	KeysFile string `yaml:"keys_file"`

	// ServiceTokensFile is the machine-token YAML for /internal/*. Optional;
	// without it, internal access is session-only once the dashboard gate lands.
	ServiceTokensFile string `yaml:"service_tokens_file"`

	// Realm is the WWW-Authenticate realm reported on 401. Defaults to "olla".
	Realm string `yaml:"realm"`
}

// Validate checks the auth settings. Disabled auth validates clean so the
// default configuration needs no auth fields.
func (c *InboundAuthConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.KeysFile) == "" {
		return errors.New("auth.keys_file must be set when auth is enabled")
	}
	return nil
}

// UsageConfig controls the append-only JSONL usage log.
//
// One file per UTC day (usage-YYYY-MM-DD.jsonl), rotated at the day boundary,
// with a per-day summary appended to usage-summary.jsonl. The log exists so
// per-consumer accounting does not depend on a database or on an external log
// pipeline: each line is one completed request (key, model, endpoint, token
// counts). Summaries are the durable, queryable shape; raw day files are the
// short-retention detail.
//
// Disabled by default: a deployment that has not opted in writes nothing.
type UsageConfig struct {
	// Enabled turns the recorder on. When false, Record is a no-op and no
	// files are created.
	Enabled bool `yaml:"enabled"`

	// Dir holds the raw day files, the summary file, and the .summarized
	// marker directory. Created 0700 on first use.
	Dir string `yaml:"dir"`

	// Instance is stamped on every record, so rows from an edge instance and a
	// pool instance can be told apart after they are merged.
	Instance string `yaml:"instance"`

	// RetentionDays is how long raw day files are kept before the rotation
	// sweep deletes them. Summaries are kept forever. Zero disables the sweep.
	RetentionDays int `yaml:"retention_days"`

	// FlushInterval bounds how long a record can sit in the buffered writer.
	// Shutdown and rotation flush unconditionally.
	FlushInterval time.Duration `yaml:"flush_interval"`

	// SummarizeOnStart backfills a summary for any completed day that has no
	// marker yet: a process that was down across midnight, or a first run over
	// day files written before summaries existed.
	SummarizeOnStart bool `yaml:"summarize_on_start"`
}

// Validate checks the usage log's settings. Disabled usage config validates
// clean so an off switch never forces the operator to fill in the rest.
func (c *UsageConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.Dir) == "" {
		return errors.New("usage.dir must not be empty when usage is enabled")
	}
	if strings.TrimSpace(c.Instance) == "" {
		return errors.New("usage.instance must not be empty when usage is enabled")
	}
	if c.RetentionDays < 0 {
		return fmt.Errorf("usage.retention_days must be >= 0 (0 keeps every raw day file), got %d", c.RetentionDays)
	}
	if c.FlushInterval <= 0 {
		return errors.New("usage.flush_interval must be > 0 when usage is enabled")
	}
	return nil
}

// CorsConfig controls browser cross-origin access to the Olla API.
// This matters when a browser-based client (OpenWebUI, a custom dashboard, etc.)
// calls Olla from a different origin. Non-browser clients (curl, SDKs, other
// services) ignore CORS headers entirely, so enabling this has no effect on them.
//
// Security note: combining AllowCredentials=true with AllowedOrigins=["*"] is
// forbidden by the CORS spec — the browser will reject the response. Validate()
// enforces this at startup rather than letting it silently break at runtime.
//
// ExposedHeaders is intentionally left empty here; the middleware phase will
// automatically expose the full X-Olla-* response header set.
type CorsConfig struct {
	AllowedOrigins   []string `yaml:"allowed_origins"`
	AllowedMethods   []string `yaml:"allowed_methods"`
	AllowedHeaders   []string `yaml:"allowed_headers"`
	ExposedHeaders   []string `yaml:"exposed_headers"`
	MaxAge           int      `yaml:"max_age"`
	Enabled          bool     `yaml:"enabled"`
	AllowCredentials bool     `yaml:"allow_credentials"`
}

// ServerConfig holds HTTP server configuration
type ServerConfig struct {
	Host string `yaml:"host"`
	// Public declares that the listener is reachable from the internet through a
	// reverse proxy (the normal deployment for this fork: bind loopback, nginx
	// terminates TLS). It makes the public-exposure guardrails fire even though
	// the bind is loopback. Also inferred when the dashboard access policy allows
	// 0.0.0.0/0 or ::/0.
	Public            bool                `yaml:"public"`
	Cors              CorsConfig          `yaml:"cors"`
	RateLimits        ServerRateLimits    `yaml:"rate_limits"`
	RequestLimits     ServerRequestLimits `yaml:"request_limits"`
	Port              int                 `yaml:"port"`
	ReadTimeout       time.Duration       `yaml:"read_timeout"`
	ReadHeaderTimeout time.Duration       `yaml:"read_header_timeout"`
	WriteTimeout      time.Duration       `yaml:"write_timeout"`
	IdleTimeout       time.Duration       `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration       `yaml:"shutdown_timeout"`
	RequestLogging    bool                `yaml:"request_logging"`
}

// Validate checks CORS configuration for spec-violating combinations that would
// silently break browser clients at runtime rather than failing loudly at startup.
func (c *CorsConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	// rs/cors treats an empty AllowedOrigins list as allow-all, which is the
	// opposite of what an operator expects when they write allowed_origins: [].
	// Require an explicit ["*"] to opt into allow-all so the intent is unambiguous.
	if len(c.AllowedOrigins) == 0 {
		return errors.New("cors: allowed_origins must not be empty when cors is enabled; set [\"*\"] to allow all origins explicitly")
	}
	if c.MaxAge < 0 {
		return fmt.Errorf("cors.max_age must be non-negative, got %d", c.MaxAge)
	}
	// The CORS spec forbids Access-Control-Allow-Origin: * when credentials are in play.
	// Browsers will refuse the response, so this is a startup error rather than a warning.
	if c.AllowCredentials {
		for _, origin := range c.AllowedOrigins {
			if origin == "*" {
				return errors.New("cors: allow_credentials=true is incompatible with allowed_origins=[\"*\"]; list explicit origins instead")
			}
		}
	}
	return nil
}

// AccessPolicyConfig is a network-layer allow rule shared by the dashboard's
// gated zones. A request must pass both checks; there is no auth behind them,
// so network restriction is the only control.
type AccessPolicyConfig struct {
	// AllowedCIDRs is matched against the TCP-layer source from r.RemoteAddr
	// only. Proxy headers (X-Forwarded-For, X-Real-IP) are never consulted,
	// under any configuration: Olla's listener legitimately binds 0.0.0.0 and
	// trusting those headers without a separate trust mechanism would let any
	// client spoof past the gate. Required, non-empty, when the zone using
	// this policy is active.
	AllowedCIDRs []string `yaml:"allowed_cidrs"`

	// AllowedHosts is matched against r.Host with the :port suffix stripped
	// and the comparison case-insensitive. May be empty: any Host that parses
	// as an IP literal is always accepted, so an operator browsing
	// via http://192.168.1.10:40114/internal/ui/ needs no entry here. List
	// only the non-IP hostnames you want to allow (e.g. a LAN mDNS name).
	AllowedHosts []string `yaml:"allowed_hosts"`

	// allowedCIDRsParsed is populated by Validate so the hot request path
	// never re-parses. Validate must run once at startup before any handler
	// wrapped by this policy accepts a request.
	allowedCIDRsParsed []*net.IPNet
}

// DashboardAuthConfig is the operator password login for the dashboard and the
// gated internal endpoints.
//
// One password, one signed cookie, no user table: the dashboard is read-only, so
// the gate exists to stop an anonymous visitor reading fleet inventory and usage
// rather than to authorise actions. Rotating session_secret invalidates every
// session ("sign out everywhere").
type DashboardAuthConfig struct {
	// Enabled turns the login gate on. When false, the dashboard keeps its
	// network-only access policy.
	Enabled bool `yaml:"enabled"`

	// PasswordHash is a pbkdf2-sha256 hash from `olla --hash-password`.
	PasswordHash string `yaml:"password_hash"`

	// SessionSecret (>= 32 bytes) signs the session cookie. Set one of this or
	// SessionSecretFile, never both.
	SessionSecret     string `yaml:"session_secret"`
	SessionSecretFile string `yaml:"session_secret_file"`

	// SessionTTL is how long a login lasts. Defaults to 12h.
	SessionTTL time.Duration `yaml:"session_ttl"`

	// SecureCookie sets the Secure flag (and the __Host- cookie name). Leave it
	// true behind TLS; it must be false only for plain-HTTP local development.
	SecureCookie bool `yaml:"secure_cookie"`

	// LoginRateLimit is the attempts-per-minute budget for the login form,
	// applied before the password KDF. Defaults to 5. Behind a reverse proxy,
	// set TrustProxyHeaders so the budget is per real client rather than one
	// bucket shared by the whole internet (which lets anyone lock the operator
	// out).
	LoginRateLimit int `yaml:"login_rate_limit"`

	// TrustProxyHeaders makes the login rate limit key on X-Forwarded-For when
	// the TCP peer is in server.rate_limits.trusted_proxy_cidrs. Only enable it
	// behind a proxy that overwrites the header
	// (`proxy_set_header X-Forwarded-For $remote_addr;`), never appends to it.
	TrustProxyHeaders bool `yaml:"trust_proxy_headers"`

	// AllowUnauthenticatedMetrics keeps /internal/metrics readable without a
	// service token while dashboard auth is on. Default false: metrics expose
	// endpoint names, health and per-model counts, which is fleet inventory an
	// anonymous internet client should not get.
	AllowUnauthenticatedMetrics bool `yaml:"allow_unauthenticated_metrics"`
}

// Validate checks the dashboard login's settings. Disabled auth validates clean.
func (c *DashboardAuthConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if !isPasswordHashLike(c.PasswordHash) {
		return errors.New("dashboard.auth.password_hash must be a pbkdf2-sha256 hash (generate one with `olla --hash-password`)")
	}
	if c.SessionSecret == "" && c.SessionSecretFile == "" {
		return errors.New("dashboard.auth needs session_secret or session_secret_file")
	}
	if c.SessionSecret != "" && c.SessionSecretFile != "" {
		return errors.New("dashboard.auth: set only one of session_secret and session_secret_file")
	}
	if c.SessionSecret != "" && len(c.SessionSecret) < 32 {
		return fmt.Errorf("dashboard.auth.session_secret must be at least 32 bytes, got %d", len(c.SessionSecret))
	}
	if c.SessionTTL < 0 {
		return errors.New("dashboard.auth.session_ttl must be >= 0")
	}
	if c.LoginRateLimit < 0 {
		return errors.New("dashboard.auth.login_rate_limit must be >= 0")
	}
	return nil
}

// isPasswordHashLike is a shape check for the pbkdf2-sha256 encoding. The auth
// package owns the authoritative parser; this keeps config free of the adapter
// import and still refuses an obvious plaintext paste at startup.
func isPasswordHashLike(s string) bool {
	parts := strings.Split(s, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	if _, err := strconv.Atoi(parts[1]); err != nil {
		return false
	}
	for _, part := range parts[2:] {
		if part == "" {
			return false
		}
		for _, r := range part {
			// Raw standard base64: letters, digits, '+', '/'.
			if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '/') {
				return false
			}
		}
	}
	return true
}

// DashboardConfig controls the embedded read-only admin dashboard, served from
// the existing HTTP listener at /internal/ui/.
type DashboardConfig struct {
	// AccessPolicy gates /internal/ui/* unconditionally whenever Enabled is
	// true. GateInternalAPI exists for forward compatibility but is inert on
	// this branch (see GateInternalAPI).
	AccessPolicy AccessPolicyConfig `yaml:"access_policy"`

	// Enabled controls whether /internal/ui/* routes are registered at all.
	// The embedded assets are always compiled into the binary; this only
	// governs whether they are ever served.
	Enabled bool `yaml:"enabled"`

	// GateInternalAPI is reserved for a later change that opts the rest of
	// /internal/* (and /version) into the same AccessPolicy. It is INERT for
	// now: setting it true has no effect. Defaults to false because
	// defaulting it on would silently break existing deployments that scrape
	// /internal/metrics or poll /internal/health from hosts the policy would
	// reject. The field ships now so that later change needs no config migration.
	GateInternalAPI bool `yaml:"gate_internal_api"`

	// Auth is the operator password login. When enabled it gates the dashboard,
	// /internal/status*, /internal/stats/*, /internal/process and /version;
	// /internal/health and the login page stay open, and machine consumers use a
	// service token (auth.service_tokens_file).
	Auth DashboardAuthConfig `yaml:"auth"`
}

// ParsedCIDRs returns the CIDR nets populated by AccessPolicyConfig.Validate.
// Returns nil if Validate has not run, which the dashboard registration helper
// treats as deny-all rather than silently allowing everything.
func (c *DashboardConfig) ParsedCIDRs() []*net.IPNet {
	return c.AccessPolicy.allowedCIDRsParsed
}

// Validate parses the access policy's CIDRs so the request path doesn't have
// to. No-op when the dashboard is disabled, so an explicit off switch validates
// clean without forcing the operator to also populate the allowlists.
//
// GateInternalAPI is deliberately inert for now (the wrapping that would
// extend AccessPolicy to the rest of /internal/* isn't implemented yet), so a
// startup slog.Warn fires when it is set true. Without the warning an operator
// who sets the flag sees silent acceptance, assumes the gate is active, and
// is surprised when /internal/* stays open. The field itself is kept so that
// later change needs no config migration.
func (c *DashboardConfig) Validate() error {
	if c.GateInternalAPI {
		slog.Warn("dashboard.gate_internal_api is set but inert on this build; /internal/* is NOT gated by the dashboard access policy",
			"gate_internal_api", true,
			"reason", "wrapping is not yet wired; treating the flag as a no-op to preserve existing monitoring scrapes")
	}
	if !c.Enabled {
		return nil
	}
	if err := c.AccessPolicy.Validate("dashboard"); err != nil {
		return fmt.Errorf("dashboard config invalid: %w", err)
	}
	return nil
}

// ValidateAccessPolicy checks the access policy's CIDRs parse and stashes the
// parsed nets on the struct for the hot path. zone names the calling config in
// errors so the operator can tell which section has the bad entry.
func (c *AccessPolicyConfig) Validate(zone string) error {
	if len(c.AllowedCIDRs) == 0 {
		return fmt.Errorf("%s: access_policy.allowed_cidrs must not be empty", zone)
	}
	parsed := make([]*net.IPNet, 0, len(c.AllowedCIDRs))
	for _, raw := range c.AllowedCIDRs {
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			return fmt.Errorf("%s: invalid access_policy.allowed_cidrs entry %q: %w", zone, raw, err)
		}
		parsed = append(parsed, network)
	}
	c.allowedCIDRsParsed = parsed
	return nil
}

// GetAddress returns the server address in host:port format
func (s *ServerConfig) GetAddress() string {
	return fmt.Sprintf("%s:%d", s.Host, s.Port)
}

// ServerRequestLimits defines request size and validation limits
type ServerRequestLimits struct {
	MaxBodySize   int64 `yaml:"max_body_size"`
	MaxHeaderSize int64 `yaml:"max_header_size"`
}

// ServerRateLimits defines rate limiting configuration
type ServerRateLimits struct {
	TrustedProxyCIDRs       []string      `yaml:"trusted_proxy_cidrs"`
	TrustedProxyCIDRsParsed []*net.IPNet  // to avoid parsing every time :D
	GlobalRequestsPerMinute int           `yaml:"global_requests_per_minute"`
	PerIPRequestsPerMinute  int           `yaml:"per_ip_requests_per_minute"`
	BurstSize               int           `yaml:"burst_size"`
	HealthRequestsPerMinute int           `yaml:"health_requests_per_minute"`
	CleanupInterval         time.Duration `yaml:"cleanup_interval"`
	TrustProxyHeaders       bool          `yaml:"trust_proxy_headers"`
}

// StickySessionConfig controls KV-cache affinity routing.
// When enabled, the balancer wrapper remembers which backend handled a conversation
// and routes subsequent turns to the same backend, maximising KV-cache reuse.
type StickySessionConfig struct {
	// KeySources lists the ordered cascade of strategies used to identify a conversation.
	// The first match wins: session_header, prefix_hash, auth_header, ip.
	KeySources     []string `yaml:"key_sources"`
	MaxSessions    uint64   `yaml:"max_sessions"`
	IdleTTLSeconds int      `yaml:"idle_ttl_seconds"`
	// PrefixHashBytes is how many leading bytes of the messages field to hash.
	// Larger values increase hash uniqueness at the cost of slightly more CPU per request.
	PrefixHashBytes int  `yaml:"prefix_hash_bytes"`
	Enabled         bool `yaml:"enabled"`
}

// ProxyConfig holds proxy-specific configuration
type ProxyConfig struct {
	ProfileFilter         *domain.FilterConfig `yaml:"profile_filter,omitempty"`
	Engine                string               `yaml:"engine"`
	LoadBalancer          string               `yaml:"load_balancer"`
	Profile               string               `yaml:"profile"`
	StickySessions        StickySessionConfig  `yaml:"sticky_sessions"`
	ConnectionTimeout     time.Duration        `yaml:"connection_timeout"`
	ConnectionKeepAlive   time.Duration        `yaml:"connection_keep_alive"`
	ResponseTimeout       time.Duration        `yaml:"response_timeout"`
	ReadTimeout           time.Duration        `yaml:"read_timeout"`
	ResponseHeaderTimeout time.Duration        `yaml:"response_header_timeout"`
	TLSHandshakeTimeout   time.Duration        `yaml:"tls_handshake_timeout"`
	RetryBackoff          time.Duration        `yaml:"retry_backoff"` // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
	StreamBufferSize      int                  `yaml:"stream_buffer_size"`
	MaxRetries            int                  `yaml:"max_retries"` // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
	Retry                 RetryConfig          `yaml:"retry"`
}

// RetryConfig controls failover between endpoints for a single request. Only
// connection failures fail over; timeouts and HTTP error statuses do not.
type RetryConfig struct {
	MaxAttempts   int  `yaml:"max_attempts"`   // 0 = every eligible endpoint once
	Enabled       bool `yaml:"enabled"`        // false = one attempt, no failover
	NonIdempotent bool `yaml:"non_idempotent"` // allow POST/PATCH/DELETE to fail over after a connection failure
}

// DiscoveryConfig holds service discovery configuration
type DiscoveryConfig struct {
	Type            string                `yaml:"type"` // Only "static" is implemented
	Static          StaticDiscoveryConfig `yaml:"static"`
	RefreshInterval time.Duration         `yaml:"refresh_interval"`
	ModelDiscovery  ModelDiscoveryConfig  `yaml:"model_discovery"`
}

// ModelDiscoveryConfig holds model discvery specific settings
type ModelDiscoveryConfig struct {
	Enabled           bool          `yaml:"enabled"`
	Interval          time.Duration `yaml:"interval"`
	Timeout           time.Duration `yaml:"timeout"`
	ConcurrentWorkers int           `yaml:"concurrent_workers"`
	RetryAttempts     int           `yaml:"retry_attempts"`
	RetryBackoff      time.Duration `yaml:"retry_backoff"`
}

// StaticDiscoveryConfig holds static endpoint configuration
type StaticDiscoveryConfig struct {
	Endpoints []EndpointConfig `yaml:"endpoints"`
}

// AuthConfig holds per-endpoint outbound authentication configuration.
// Inline credential and _file variants are mutually exclusive; validation
// (fatal startup error on conflict) is enforced in P3.
type AuthConfig struct {
	// header overrides the default header name for api_key auth (default X-Api-Key).
	Header       string `yaml:"header,omitempty"`
	Token        string `yaml:"token,omitempty"`
	TokenFile    string `yaml:"token_file,omitempty"`
	Key          string `yaml:"key,omitempty"`
	KeyFile      string `yaml:"key_file,omitempty"`
	Username     string `yaml:"username,omitempty"`
	UsernameFile string `yaml:"username_file,omitempty"`
	Password     string `yaml:"password,omitempty"`
	PasswordFile string `yaml:"password_file,omitempty"`
	Type         string `yaml:"type,omitempty"`
}

// EndpointConfig holds configuration for an AI inference endpoint
type EndpointConfig struct {
	ModelFilter *domain.FilterConfig `yaml:"model_filter,omitempty"`
	Auth        *AuthConfig          `yaml:"auth,omitempty"`
	Headers     map[string]string    `yaml:"headers,omitempty"`
	// Priority uses a pointer so nil means "omitted in config" rather than explicitly zero.
	// This lets applyEndpointDefaults distinguish "user set 0" from "user said nothing",
	// since 0 is a valid, lower-than-default priority value.
	Priority       *int          `yaml:"priority"`
	URL            string        `yaml:"url"`
	Name           string        `yaml:"name"`
	Type           string        `yaml:"type"`
	HealthCheckURL string        `yaml:"health_check_url"`
	ModelURL       string        `yaml:"model_url"`
	CheckInterval  time.Duration `yaml:"check_interval"`
	CheckTimeout   time.Duration `yaml:"check_timeout"`
	PreservePath   bool          `yaml:"preserve_path"`
}

// LoggingConfig holds logging configuration
type LoggingConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
	Output string `yaml:"output"`
}

// EngineeringConfig holds development/debugging configuration
type EngineeringConfig struct {
	ShowNerdStats bool `yaml:"show_nerdstats"`
}

// ModelRegistryConfig holds model registry configuration
type ModelRegistryConfig struct {
	Type            string               `yaml:"type"`
	RoutingStrategy ModelRoutingStrategy `yaml:"routing_strategy"`
	Unification     UnificationConfig    `yaml:"unification"`
	EnableUnifier   bool                 `yaml:"enable_unifier"`
}

// ModelRoutingStrategy configures how models are routed when not all endpoints have them
type ModelRoutingStrategy struct {
	Type    string                      `yaml:"type"` // strict, optimistic, discovery
	Options ModelRoutingStrategyOptions `yaml:"options"`
}

// ModelRoutingStrategyOptions holds routing strategy configuration
type ModelRoutingStrategyOptions struct {
	FallbackBehavior       string        `yaml:"fallback_behavior"` // compatible_only, none, all
	DiscoveryTimeout       time.Duration `yaml:"discovery_timeout"`
	DiscoveryRefreshOnMiss bool          `yaml:"discovery_refresh_on_miss"`
}

// UnificationConfig holds model unification configuration. Kept to only the
// fields NewUnifiedMemoryModelRegistry actually consumes - Enabled, CacheTTL,
// CustomRules and FamilyOverrides used to exist here too but were parsed and
// silently ignored, so accepted configuration had no runtime effect. Removed
// rather than left as a trap for the next field added here.
type UnificationConfig struct {
	StaleThreshold  time.Duration `yaml:"stale_threshold"`
	CleanupInterval time.Duration `yaml:"cleanup_interval"`
}

// TranslatorsConfig holds translator-specific configuration
type TranslatorsConfig struct {
	Anthropic AnthropicTranslatorConfig `yaml:"anthropic"`
}

// Validate validates all translator configurations
// Provides defence-in-depth by ensuring all translator configs are valid
func (c *TranslatorsConfig) Validate() error {
	if err := c.Anthropic.Validate(); err != nil {
		return fmt.Errorf("anthropic translator config invalid: %w", err)
	}
	return nil
}

// MaxAnthropicMessageSize is the maximum allowed message size for Anthropic API requests (100 MiB)
const MaxAnthropicMessageSize = 100 << 20

// AnthropicTranslatorConfig holds configuration for the Anthropic translator
type AnthropicTranslatorConfig struct {
	Inspector      InspectorConfig `yaml:"inspector"`
	MaxMessageSize int64           `yaml:"max_message_size"`
	Enabled        bool            `yaml:"enabled"`

	// PassthroughEnabled controls whether requests can be forwarded directly
	// to backends that natively support the Anthropic Messages API, bypassing
	// the Anthropic-to-OpenAI translation pipeline (olla v0.0.23+).
	PassthroughEnabled bool `yaml:"passthrough_enabled"`
}

// InspectorConfig holds configuration for request/response inspection
type InspectorConfig struct {
	OutputDir     string `yaml:"output_dir"`
	SessionHeader string `yaml:"session_header"`
	Enabled       bool   `yaml:"enabled"`
}

// validHTTPHeaderPattern matches valid HTTP header names per RFC 7230
// Header names must be tokens (alphanumeric and !#$%&'*+-.^_`|~)
var validHTTPHeaderPattern = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+\-.^_` + "`" + `|~]+$`)

// validateOutputPath checks if a path is dangerous system path
// Prevents writing to critical system directories
func validateOutputPath(cleanPath string) error {
	// Convert to absolute path for checking
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return fmt.Errorf("invalid output_dir path: %w", err)
	}

	// Normalize for case-insensitive comparison on Windows
	absPathLower := strings.ToLower(absPath)
	cleanPathLower := strings.ToLower(cleanPath)

	// Unix-specific dangerous paths (only check on Unix-like systems)
	unixDangerousPaths := []string{
		"/etc",
		"/var",
		"/usr",
		"/bin",
		"/sbin",
		"/boot",
		"/sys",
		"/proc",
		"/dev",
		"/root",
	}

	// Windows-specific dangerous paths
	windowsDangerousPaths := []string{
		"c:\\windows",
		"c:\\program files",
		"c:\\program files (x86)",
	}

	// Universal dangerous paths (root directories)
	universalDangerousPaths := []string{
		"/",
		"\\",
		"c:\\",
	}

	// Check universal dangerous paths
	for _, dangerous := range universalDangerousPaths {
		dangerousLower := strings.ToLower(dangerous)
		if cleanPathLower == dangerousLower || absPathLower == dangerousLower {
			return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
		}
	}

	// Check Unix paths only if the path starts with / (Unix-style)
	if strings.HasPrefix(cleanPath, "/") {
		for _, dangerous := range unixDangerousPaths {
			dangerousWithSep := dangerous + "/"
			if cleanPath == dangerous || strings.HasPrefix(cleanPath, dangerousWithSep) {
				return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
			}
			// Also check absolute path
			if absPath == dangerous || strings.HasPrefix(absPath, dangerousWithSep) {
				return fmt.Errorf("output_dir resolves to dangerous system path: %s", absPath)
			}
		}
	}

	// Check Windows paths
	// Normalise both clean and absolute paths to Windows-style separators for matching
	cleanWin := strings.ReplaceAll(cleanPathLower, "/", "\\")
	absWin := strings.ReplaceAll(absPathLower, "/", "\\")
	for _, dangerous := range windowsDangerousPaths {
		dangerousLower := strings.ToLower(dangerous)
		dangerousWithSep := dangerousLower + "\\"
		if cleanWin == dangerousLower || strings.HasPrefix(cleanWin, dangerousWithSep) ||
			absWin == dangerousLower || strings.HasPrefix(absWin, dangerousWithSep) {
			return fmt.Errorf("output_dir cannot be set to dangerous system path: %s", cleanPath)
		}
	}

	return nil
}

// Validate validates the inspector configuration
// Prevents dangerous output paths and ensures session header is valid
func (c *InspectorConfig) Validate() error {
	if !c.Enabled {
		return nil // Skip validation if disabled
	}

	// Validate output directory is not a dangerous path
	if c.OutputDir == "" {
		// Set sensible default
		c.OutputDir = "./inspector-logs"
	} else {
		// Clean the path to normalize it
		cleanPath := filepath.Clean(c.OutputDir)

		// Check for dangerous paths based on platform
		if err := validateOutputPath(cleanPath); err != nil {
			return err
		}

		c.OutputDir = cleanPath
	}

	// Validate session header is a valid HTTP header name
	if c.SessionHeader == "" {
		// Set default
		c.SessionHeader = "X-Session-ID"
	} else {
		// Remove any whitespace
		c.SessionHeader = strings.TrimSpace(c.SessionHeader)

		// Validate against HTTP header name rules (RFC 7230)
		if !validHTTPHeaderPattern.MatchString(c.SessionHeader) {
			return fmt.Errorf("session_header contains invalid characters (must be valid HTTP header name): %s", c.SessionHeader)
		}

		// Additional checks for common mistakes
		if strings.Contains(c.SessionHeader, " ") {
			return fmt.Errorf("session_header cannot contain spaces: %s", c.SessionHeader)
		}
		if strings.Contains(c.SessionHeader, ":") {
			return fmt.Errorf("session_header cannot contain colons: %s", c.SessionHeader)
		}
	}

	return nil
}

// Validate validates the Anthropic translator configuration
// Ensures message size is within safe bounds to prevent DoS and API errors
func (c *AnthropicTranslatorConfig) Validate() error {
	if c.MaxMessageSize < 0 {
		return fmt.Errorf("max_message_size must be non-negative, got %d", c.MaxMessageSize)
	}
	if c.MaxMessageSize > MaxAnthropicMessageSize {
		return fmt.Errorf("max_message_size exceeds 100 MiB safety limit, got %d", c.MaxMessageSize)
	}

	// Validate inspector configuration
	if err := c.Inspector.Validate(); err != nil {
		return fmt.Errorf("inspector config invalid: %w", err)
	}

	return nil
}

// ValidateModelAliases validates the model alias configuration.
// Returns an error for invalid configurations that would cause runtime failures.
// Logs warnings for non-fatal issues like duplicate model names.
func (c *Config) ValidateModelAliases() error {
	if len(c.ModelAliases) == 0 {
		return nil // no aliases configured, nothing to validate
	}

	endpointNames := c.EndpointNameCounts()

	for aliasName, actualModels := range c.ModelAliases {
		// Empty alias name
		if aliasName == "" {
			return errors.New("model alias name cannot be empty")
		}

		// Whitespace in alias name
		if strings.TrimSpace(aliasName) != aliasName {
			return fmt.Errorf("model alias %q contains leading/trailing whitespace", aliasName)
		}

		// Empty model list
		if len(actualModels) == 0 {
			return fmt.Errorf("model alias %q has no actual models configured", aliasName)
		}

		// Check each model name in the list
		seen := make(map[string]bool)
		for i, modelName := range actualModels {
			if modelName == "" {
				return fmt.Errorf("model alias %q has empty model name at position %d", aliasName, i)
			}
			if strings.TrimSpace(modelName) != modelName {
				return fmt.Errorf("model alias %q has a target with leading/trailing whitespace at position %d: %q", aliasName, i, modelName)
			}

			// An endpoint-scoped target must name a model, and the endpoint name
			// must resolve to exactly one backend - otherwise the alias would
			// route to whichever of two identically named endpoints won a race.
			if endpoint, model, found := strings.Cut(modelName, "/"); found {
				if count, known := endpointNames[endpoint]; known {
					if model == "" {
						return fmt.Errorf("model alias %q has endpoint-scoped target %q with an empty model name", aliasName, modelName)
					}
					if count > 1 {
						return fmt.Errorf("model alias %q targets endpoint %q, which %d endpoints share; endpoint names must be unique for aliases to route to one backend", aliasName, endpoint, count)
					}
				}
			}

			// Duplicate model names (warning, not a fatal error)
			if seen[modelName] {
				slog.Warn("Duplicate model name in alias configuration",
					"alias", aliasName,
					"model", modelName)
			}
			seen[modelName] = true
		}
	}

	return nil
}
