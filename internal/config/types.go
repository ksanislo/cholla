package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"regexp"
	"slices"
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
	// Example:
	//   model_aliases:
	//     gpt-oss-120b:
	//       - gpt-oss:120b
	//       - gpt-oss-120b-MLX
	//       - gguf_gpt_oss_120b.gguf
	ModelAliases map[string][]string `yaml:"model_aliases,omitempty"`
	// ranking is what ModelRankingFile held at startup.
	ranking *ModelRanking
	// lastRanking takes the place of a ModelRankingFile that cannot be used, and
	// leaveRankingFile keeps it from being read at all. Both are only for a running Olla.
	lastRanking *ModelRanking
	Logging     LoggingConfig `yaml:"logging"`
	// ModelRankingFile ranks models and says which one each task needs at least. Changes to
	// it take effect while running.
	ModelRankingFile string `yaml:"model_ranking_file,omitempty"`
	// DefaultModel is the task, alias or model that answers chats which name no model, or one
	// that nothing here knows. Changes take effect while running.
	DefaultModel string `yaml:"default_model,omitempty"`
	// HistoryFolder is where the history of requests is kept, "off" for nowhere, or empty for
	// a folder that suits. See HistoryPlace.
	HistoryFolder string        `yaml:"history_folder,omitempty"`
	Filename      string        `yaml:"-"`
	Quality       QualityConfig `yaml:"quality,omitempty"`
	// Clients are the users of Olla and their keys. Empty means no key is needed.
	Clients []ClientConfig `yaml:"clients,omitempty"`
	// LimitGroups are limits that several clients share, by name, for the clients that name
	// one in limit_group. Empty means every client is limited on its own.
	LimitGroups map[string]LimitGroupConfig `yaml:"limit_groups,omitempty"`
	// QualityTiers ranks models, best tier first, for requests that name a minimum tier.
	QualityTiers     []QualityTier       `yaml:"quality_tiers,omitempty"`
	UnknownKeys      []UnknownKey        `yaml:"-"` // keys in the file that nothing reads
	Dashboard        DashboardConfig     `yaml:"dashboard"`
	Translators      TranslatorsConfig   `yaml:"translators"`
	ModelRegistry    ModelRegistryConfig `yaml:"model_registry"`
	Discovery        DiscoveryConfig     `yaml:"discovery"`
	Server           ServerConfig        `yaml:"server"`
	Proxy            ProxyConfig         `yaml:"proxy"`
	leaveRankingFile bool
	Engineering      EngineeringConfig `yaml:"engineering"`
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
	Host              string              `yaml:"host"`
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
	// RequireClients refuses to start without clients, which would leave Olla open.
	RequireClients bool `yaml:"require_clients"`
	// RootRoutes also serves /health and the common /v1 routes without a prefix, for programs
	// that used a single backend or llama-swap at this address before.
	RootRoutes bool `yaml:"root_routes"`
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
		if slices.Contains(c.AllowedOrigins, "*") {
			return errors.New("cors: allow_credentials=true is incompatible with allowed_origins=[\"*\"]; list explicit origins instead")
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

// DashboardConfig controls the embedded read-only admin dashboard, served from
// the existing HTTP listener at /internal/ui/.
type DashboardConfig struct {
	// AccessPolicy gates /internal/ui/* unconditionally whenever Enabled is
	// true. GateInternalAPI exists for forward compatibility but is inert on
	// this branch (see GateInternalAPI).
	AccessPolicy AccessPolicyConfig `yaml:"access_policy"`

	// LetsIn reports whether the client keys let a connection from remoteAddr in without a key.
	// The program sets it, and it is asked for each visitor, since clients change while it runs.
	LetsIn func(remoteAddr string) bool `yaml:"-"`

	// Title replaces "Cholla" in the page's heading and the browser tab.
	Title string `yaml:"title,omitempty"`

	// ViewerKeyFile holds the key with which a reverse proxy passes on visitors it has
	// logged in. It opens the dashboard and the data shown there, and nothing else.
	ViewerKeyFile string `yaml:"viewer_key_file,omitempty"`

	// MachinePages says who may open the hosts' own pages through the dashboard's address.
	MachinePages MachinePagesConfig `yaml:"machine_pages,omitempty"`

	// Links lead from the dashboard to other pages.
	Links []DashboardLink `yaml:"links,omitempty"`

	// Enabled controls whether /internal/ui/* routes are registered at all.
	// The embedded assets are always compiled into the binary; this only
	// governs whether they are ever served.
	Enabled bool `yaml:"enabled"`

	// followsClients is set if LetsIn counts, see FollowsClients.
	followsClients bool

	// GateInternalAPI is reserved for a later change that opts the rest of
	// /internal/* (and /version) into the same AccessPolicy. It is INERT for
	// now: setting it true has no effect. Defaults to false because
	// defaulting it on would silently break existing deployments that scrape
	// /internal/metrics or poll /internal/health from hosts the policy would
	// reject. The field ships now so that later change needs no config migration.
	GateInternalAPI bool `yaml:"gate_internal_api"`
}

// ParsedCIDRs returns the CIDR nets populated by AccessPolicyConfig.Validate.
// Returns nil if Validate has not run, which the dashboard registration helper
// treats as deny-all rather than silently allowing everything.
func (c *DashboardConfig) ParsedCIDRs() []*net.IPNet {
	return c.AccessPolicy.allowedCIDRsParsed
}

// FollowsClients reports whether whoever may use the gateway without a key, for the network they
// connect from, may open the dashboard too. It is so unless the config has allowed_cidrs of its own,
// which then count alone, or a viewer key, without which nobody from outside gets in.
func (c *DashboardConfig) FollowsClients() bool { return c.Enabled && c.followsClients }

// OpenTo reports whether the dashboard is open to remoteAddr for that reason.
func (c *DashboardConfig) OpenTo(remoteAddr string) bool {
	return c.FollowsClients() && c.LetsIn != nil && c.LetsIn(remoteAddr)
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
	if err := c.MachinePages.validate(); err != nil {
		return fmt.Errorf("dashboard config invalid: %w", err)
	}
	if err := c.validateLabels(); err != nil {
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

// GetAddress returns the listen address in host:port format. IPv6 hosts may be
// written bare ("::", "::1") or bracketed ("[::]") in config; both bind. A bare
// literal can't go through Sprintf("%s:%d") because ":::40114" is unparseable,
// so one pair of brackets is stripped and net.JoinHostPort re-adds them where
// the address family needs them. An empty host stays ":port" (all interfaces).
func (s *ServerConfig) GetAddress() string {
	host := s.Host
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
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
	// The first match wins: session_header, prefix_hash, auth_header, ip. The exception is
	// conversation together with session_header, where either finds the pin of the other.
	KeySources []string `yaml:"key_sources"`
	// SessionHeaders are the request headers session_header reads, the first one present
	// winning. Empty means X-Olla-Session-ID.
	SessionHeaders []string `yaml:"session_headers"`
	// SessionBodyFields are JSON fields session_header reads when no header is present.
	SessionBodyFields []string `yaml:"session_body_fields"`
	MaxSessions       uint64   `yaml:"max_sessions"`
	IdleTTLSeconds    int      `yaml:"idle_ttl_seconds"`
	// MaxWaitSeconds caps how long a queued request waits for its conversation's own host
	// while another one could answer it. The wait follows the length of the conversation. 0
	// waits as long as the queue allows.
	MaxWaitSeconds int `yaml:"max_wait_seconds"`
	// PrefixHashBytes is how many leading bytes of the messages field to hash.
	// Larger values increase hash uniqueness at the cost of slightly more CPU per request.
	PrefixHashBytes int `yaml:"prefix_hash_bytes"`
	// ReturnToPriority lets a queued conversation leave its host for one with a higher
	// priority that has a suitable model loaded and a free place.
	ReturnToPriority bool `yaml:"return_to_priority"`
	Enabled          bool `yaml:"enabled"`
}

// ProxyConfig holds proxy-specific configuration
type ProxyConfig struct {
	ProfileFilter         *domain.FilterConfig `yaml:"profile_filter,omitempty"`
	Engine                string               `yaml:"engine"`
	LoadBalancer          string               `yaml:"load_balancer"`
	Profile               string               `yaml:"profile"`
	ModelAffinity         ModelAffinityConfig  `yaml:"model_affinity"`
	RankRouting           RankRoutingConfig    `yaml:"rank_routing"`
	StickySessions        StickySessionConfig  `yaml:"sticky_sessions"`
	Queue                 QueueConfig          `yaml:"queue"`
	Retry                 RetryConfig          `yaml:"retry"`
	ContextFit            ContextFitConfig     `yaml:"context_fit"`
	ConnectionTimeout     time.Duration        `yaml:"connection_timeout"`
	ConnectionKeepAlive   time.Duration        `yaml:"connection_keep_alive"`
	ResponseTimeout       time.Duration        `yaml:"response_timeout"`
	ReadTimeout           time.Duration        `yaml:"read_timeout"`
	ResponseHeaderTimeout time.Duration        `yaml:"response_header_timeout"`
	TLSHandshakeTimeout   time.Duration        `yaml:"tls_handshake_timeout"`
	RetryBackoff          time.Duration        `yaml:"retry_backoff"` // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
	StreamBufferSize      int                  `yaml:"stream_buffer_size"`
	PriorityBusyThreshold int                  `yaml:"priority_busy_threshold"` // 0 = strict priority; positive = spill over at this many active connections
	MaxRetries            int                  `yaml:"max_retries"`             // Deprecated: unused, set proxy.retry instead. TODO: Removal: v0.1.0
}

// RankRoutingConfig makes the priority balancer treat requests by the rank their client
// gave them, 0 (least important) to 9. It only affects which endpoint is chosen: the
// header and body are forwarded untouched for the backend to act on.
type RankRoutingConfig struct {
	// BodyField is the top-level JSON field read before Headers. Empty disables it.
	BodyField string `yaml:"body_field"`
	// RankHeader and RankField are for backends that take a whole number from 0 to 9
	// separately from a priority level. They are read first, and a client's max_rank is
	// then stated here, leaving the level at normal. Empty, the default, disables them.
	RankHeader string `yaml:"rank_header"`
	RankField  string `yaml:"rank_field"`
	// Headers are tried in order until one holds a usable rank.
	Headers []string `yaml:"headers"`
	// DefaultRank applies when the request carries no usable rank.
	DefaultRank int `yaml:"default_rank"`
	// LowMax and NormalMax are the highest ranks of their bands; above them is high.
	LowMax    int  `yaml:"low_max"`
	NormalMax int  `yaml:"normal_max"`
	Enabled   bool `yaml:"enabled"`
}

// QueueConfig makes requests for a completion wait in Olla until an endpoint has a free
// place, instead of sending them to a full one. Other requests, such as embeddings and
// model lists, never wait.
type QueueConfig struct {
	// MaxWait is how long a request may wait altogether before it is answered 503.
	MaxWait time.Duration `yaml:"max_wait"`
	// RetryAfter is what that answer tells the client to wait before it tries again.
	RetryAfter time.Duration `yaml:"retry_after"`
	// AgeStep raises a waiting request by one rank each time it passes, up to
	// domain.MaxWaitedRank, so that a stream of others up to that rank cannot keep it waiting
	// for ever. 0 never raises it.
	AgeStep time.Duration `yaml:"age_step"`
	// MaxQueuedBytes bounds the memory held by the bodies of waiting requests.
	MaxQueuedBytes int64 `yaml:"max_queued_bytes"`
	// MaxQueued and MaxQueuedPerClient bound how many requests wait. 0 means no limit.
	MaxQueued          int  `yaml:"max_queued"`
	MaxQueuedPerClient int  `yaml:"max_queued_per_client"`
	Enabled            bool `yaml:"enabled"`
}

// ContextFitConfig leaves out endpoints whose context is too small for a request while
// another one's is large enough.
type ContextFitConfig struct {
	// BytesPerToken turns the length of a request's text into an estimate of its tokens. A
	// lower number estimates more tokens.
	BytesPerToken float64 `yaml:"bytes_per_token"`
	Enabled       bool    `yaml:"enabled"`
}

// ModelAffinityConfig tunes how the priority balancer avoids evicting models that are
// in use. It only applies to endpoints with a loaded_models_url.
type ModelAffinityConfig struct {
	// AlongsideModels are models the backends keep loaded next to the others, such as a
	// small embedding model on CPU. They never count as occupying an endpoint.
	AlongsideModels []string `yaml:"alongside_models"`
	// HotOverflow is how many requests above its limit an endpoint already holding the
	// model takes before another endpoint is made to swap to it.
	HotOverflow int `yaml:"hot_overflow"`
	// SwapProtect is how long after a pinned conversation's last turn its model still
	// counts as in use.
	SwapProtect time.Duration `yaml:"swap_protect"`
	// LoadEmptyAtPercent is how full the loaded endpoints must be before Olla makes an empty
	// one load the model, with a small request of its own. 0 never does.
	LoadEmptyAtPercent int `yaml:"load_empty_at_percent"`
}

// RetryConfig controls failover between endpoints for a single request. Only
// connection failures fail over, including a connect that times out, and a 503 with a
// Retry-After header, by which a backend declines a request it has not started. Timeouts
// after connecting and other HTTP error statuses do not.
type RetryConfig struct {
	// UnavailableWait is how long a request may wait and try again when every endpoint
	// declined it with a 503. 0 passes the 503 on at once.
	UnavailableWait time.Duration `yaml:"unavailable_wait"`

	MaxAttempts   int  `yaml:"max_attempts"`   // 0 = every eligible endpoint once
	Enabled       bool `yaml:"enabled"`        // false = one attempt, no failover
	NonIdempotent bool `yaml:"non_idempotent"` // allow POST/PATCH/DELETE to fail over after a connection failure
}

// DiscoveryConfig holds service discovery configuration
type DiscoveryConfig struct {
	Type            string                `yaml:"type"` // Only "static" is implemented
	Static          StaticDiscoveryConfig `yaml:"static"`
	RefreshInterval time.Duration         `yaml:"refresh_interval"`
	// HealthTickInterval is how often the health scheduler looks for endpoints due
	// a check. It is the floor on detection latency whatever check_interval says.
	HealthTickInterval time.Duration        `yaml:"health_tick_interval"`
	ModelDiscovery     ModelDiscoveryConfig `yaml:"model_discovery"`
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
	// ForwardClientKey sends each client's own key with its requests instead of this
	// credential, which then only serves Olla's health checks and model polling.
	ForwardClientKey bool `yaml:"forward_client_key,omitempty"`
}

// EndpointConfig holds configuration for an AI inference endpoint
type EndpointConfig struct {
	ModelFilter *domain.FilterConfig `yaml:"model_filter,omitempty"`
	Auth        *AuthConfig          `yaml:"auth,omitempty"`
	Headers     map[string]string    `yaml:"headers,omitempty"`
	// Priority uses a pointer so nil means "omitted in config" rather than explicitly zero.
	// This lets applyEndpointDefaults distinguish "user set 0" from "user said nothing",
	// since 0 is a valid, lower-than-default priority value.
	Priority *int `yaml:"priority"`
	// ReturnToPriority overrides proxy.sticky_sessions.return_to_priority for the chats here.
	ReturnToPriority *bool  `yaml:"return_to_priority"`
	URL              string `yaml:"url"`
	Name             string `yaml:"name"`
	Type             string `yaml:"type"`
	HealthCheckURL   string `yaml:"health_check_url"`
	ModelURL         string `yaml:"model_url"`
	// LoadedModelsURL reports which models the backend holds in memory. Optional.
	LoadedModelsURL string `yaml:"loaded_models_url"`
	// LoadedModelsFormat is the format of that report: "llama-swap" (GET /running, the
	// default) or "saguaro" (GET /health).
	LoadedModelsFormat string `yaml:"loaded_models_format"`
	// SlotsURL lists the backend's slots in llama.cpp's format, which counts requests that
	// reached it without Olla. Without LoadedModelsURL it is for a server that runs one model,
	// such as llama.cpp's own, which then counts as loaded. Optional.
	SlotsURL string `yaml:"slots_url"`
	// LoadClass says when the endpoint takes new chats by its class: all-first, front-loaded,
	// normal, rear-loaded or all-last. It stands in for priority and join_at_percent, which
	// may not be set beside it. An endpoint that says nothing is normal.
	LoadClass string `yaml:"load_class,omitempty"`
	// HoldFiles pause the endpoint while any of them exists. A directory counts while it
	// has a *.json file whose "until" time has not passed.
	HoldFiles []string `yaml:"hold_files,omitempty"`
	// IdleUnload is after how long without a request the backend unloads its model. With
	// OnlyWhenLoaded the endpoint then stops counting as loaded a little earlier.
	IdleUnload    time.Duration `yaml:"idle_unload"`
	CheckInterval time.Duration `yaml:"check_interval"`
	CheckTimeout  time.Duration `yaml:"check_timeout"`
	// MaxActive overrides proxy.priority_busy_threshold for this endpoint, because
	// backends in one fleet rarely have the same capacity. 0 inherits the global value.
	MaxActive int `yaml:"max_active"`
	// ReservedSlots of the places under that limit are only for requests with a rank above
	// proxy.rank_routing.low_max. Without proxy.queue it is a preference, not a limit.
	ReservedSlots int `yaml:"reserved_slots"`
	// JoinAtPercent lets the endpoint take new requests once those with a higher priority are
	// this full, and not only when they have no place left. 0 is off.
	JoinAtPercent int `yaml:"join_at_percent"`
	// ContextSize is the largest context to send here, in tokens, for proxy.context_fit. A
	// smaller one that the backend reports wins. 0 relies on that report alone.
	ContextSize int64 `yaml:"context_size"`
	// OfflineAfter is how many health checks in a row must fail before a working endpoint
	// counts as offline. 0 means 1.
	OfflineAfter int `yaml:"offline_after"`
	// PauseWhenVRAMOtherGB pauses a Saguaro while other programs hold more than this many GiB
	// of any of its cards. 0 never does.
	PauseWhenVRAMOtherGB float64 `yaml:"pause_when_vram_other_gb"`
	// OnlyWhenLoaded never sends a request that would make the backend load a model.
	OnlyWhenLoaded bool `yaml:"only_when_loaded"`
	// NoLoads is the same for a trial beside the live instance, and is no setting: see
	// Availability.WithoutLoads.
	NoLoads bool `yaml:"-"`
	// ModelSlots also reads the slots of each model that llama-swap runs, at the address its
	// loaded_models_url gives. That counts requests which reach llama-swap without Olla.
	ModelSlots   bool `yaml:"model_slots"`
	PreservePath bool `yaml:"preserve_path"`
	// Peer marks an endpoint that is another Olla. Its health, models and free capacity
	// then come from that Olla's own report.
	Peer bool `yaml:"peer"`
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
