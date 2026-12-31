package security

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/time/rate"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
	"github.com/thushan/olla/pkg/envresolver"
)

// minClientKeyLength keeps guessable keys out. Failed attempts are not limited per
// address, so a key's length is what stands between it and a guess.
const minClientKeyLength = 16

// ClientRegistry recognises clients by their Olla key. It is read-only once built.
type ClientRegistry struct {
	// clients is keyed by the SHA-256 of the key: a lookup then takes no longer for a
	// nearly right key than for a wrong one, and the keys are not held in memory.
	clients map[[sha256.Size]byte]*AuthenticatedClient
	// viewer is the hash of the dashboard's viewer key, nil without one.
	viewer *[sha256.Size]byte
	// networks are the clients without a key. No two overlap.
	networks []networkClient
}

// AuthenticatedClient is a recognised client and its request allowance.
type AuthenticatedClient struct {
	Client  *domain.Client
	limiter *rate.Limiter // nil when unlimited
}

// NewClientRegistry resolves the configured clients, or returns nil when there are none.
// Errors name the client and endpoint but never a secret.
func NewClientRegistry(cfg *config.Config) (*ClientRegistry, error) {
	if len(cfg.Clients) == 0 {
		return nil, nil //nolint:nilnil // nil means client keys are not required
	}

	endpoints := make(map[string]*config.EndpointConfig, len(cfg.Discovery.Static.Endpoints))
	for i := range cfg.Discovery.Static.Endpoints {
		ep := &cfg.Discovery.Static.Endpoints[i]
		if ep.Name == "" {
			return nil, fmt.Errorf("discovery.static.endpoints[%d]: name is required when clients are configured", i)
		}
		if _, dup := endpoints[ep.Name]; dup {
			return nil, fmt.Errorf("endpoint name %q is used twice; names must be unique when clients are configured", ep.Name)
		}
		endpoints[ep.Name] = ep
	}

	r := &ClientRegistry{clients: make(map[[sha256.Size]byte]*AuthenticatedClient, len(cfg.Clients))}
	names := make(map[string]struct{}, len(cfg.Clients))
	for i := range cfg.Clients {
		c := &cfg.Clients[i]
		if c.Name == "" || !isPrintable(c.Name) {
			return nil, fmt.Errorf("clients[%d]: name must be printable ASCII without spaces, and not empty", i)
		}
		if _, dup := names[strings.ToLower(c.Name)]; dup {
			return nil, fmt.Errorf("client %q: name is used twice", c.Name)
		}
		names[strings.ToLower(c.Name)] = struct{}{}

		if err := r.add(c, endpoints, cfg); err != nil {
			return nil, fmt.Errorf("client %q: %w", c.Name, err)
		}
	}
	if cfg.Dashboard.Enabled && cfg.Dashboard.ViewerKeyFile != "" {
		if err := r.addViewer(cfg.Dashboard.ViewerKeyFile); err != nil {
			return nil, fmt.Errorf("dashboard.viewer_key_file: %w", err)
		}
	}
	return r, nil
}

func (r *ClientRegistry) addViewer(file string) error {
	key, err := resolveClientSecret("", file)
	if err != nil {
		return err
	}
	if len(key) < minClientKeyLength {
		return fmt.Errorf("key must be at least %d characters", minClientKeyLength)
	}
	hash := sha256.Sum256([]byte(key))
	if client, dup := r.clients[hash]; dup {
		return fmt.Errorf("key is the same as client %q's; it must be one of its own", client.Client.Name)
	}
	r.viewer = &hash
	return nil
}

// IsViewer reports whether keys, the values of the viewer key header, are the one viewer
// key. More than one value means that somebody added to what the proxy sent.
func (r *ClientRegistry) IsViewer(keys []string) bool {
	return r.viewer != nil && len(keys) == 1 && sha256.Sum256([]byte(keys[0])) == *r.viewer
}

func (r *ClientRegistry) add(c *config.ClientConfig, endpoints map[string]*config.EndpointConfig, cfg *config.Config) error {
	client, err := newAuthenticatedClient(c, endpoints, cfg)
	if err != nil {
		return err
	}
	if len(c.TrustedNetworks) > 0 {
		return r.addNetworks(c, client)
	}
	if c.AcceptWrongKey {
		return errors.New("accept_wrong_key only matters together with trusted_networks")
	}
	key, err := resolveClientSecret(c.Key, c.KeyFile)
	if err != nil {
		return err
	}
	if len(key) < minClientKeyLength {
		return fmt.Errorf("key must be at least %d characters", minClientKeyLength)
	}
	hash := sha256.Sum256([]byte(key))
	if other, dup := r.clients[hash]; dup {
		return fmt.Errorf("key is the same as client %q's", other.Client.Name)
	}
	r.clients[hash] = client
	return nil
}

// newAuthenticatedClient checks everything about a client but how it is recognised.
func newAuthenticatedClient(c *config.ClientConfig, endpoints map[string]*config.EndpointConfig, cfg *config.Config) (*AuthenticatedClient, error) {
	if c.MaxRank != nil && (*c.MaxRank < 0 || *c.MaxRank > domain.MaxRank) {
		return nil, fmt.Errorf("max_rank must be between 0 and %d, got %d", domain.MaxRank, *c.MaxRank)
	}
	if rank := &cfg.Proxy.RankRouting; c.MaxRank != nil && rank.RankHeader == "" && rank.BodyField == "" && !slices.ContainsFunc(rank.Headers, func(h string) bool { return h != "" }) {
		return nil, errors.New("max_rank has no effect: proxy.rank_routing sets neither headers nor body_field")
	}
	if c.RequestsPerMinute < 0 {
		return nil, fmt.Errorf("requests_per_minute must be >= 0, got %d", c.RequestsPerMinute)
	}

	if c.MaxConcurrent < 0 {
		return nil, fmt.Errorf("max_concurrent must be >= 0, got %d", c.MaxConcurrent)
	}

	if c.LeaveFree < 0 {
		return nil, fmt.Errorf("leave_free must be >= 0, got %d", c.LeaveFree)
	}

	if c.SwapProtect != nil && *c.SwapProtect < 0 {
		return nil, fmt.Errorf("swap_protect must be >= 0, got %v", *c.SwapProtect)
	}

	client := &domain.Client{
		Name:     c.Name,
		MaxRank:  c.MaxRank,
		Keychain: make(map[string]domain.ClientCredential, len(c.Keychain)),

		MaxConcurrent: c.MaxConcurrent,
		LeaveFree:     c.LeaveFree,
		SwapProtect:   c.SwapProtect,
		OrBetter:      c.OrBetter,
		AnyModel:      c.AnyModel,
		AllowAllPaths: c.AllowAllPaths,
		ShowHosts:     c.ShowHosts,
	}
	for name, entry := range c.Keychain {
		credential, err := resolveKeychainEntry(entry, endpoints[name])
		if err != nil {
			return nil, fmt.Errorf("keychain endpoint %q: %w", name, err)
		}
		if entry.MaxConcurrent < 0 {
			return nil, fmt.Errorf("keychain endpoint %q: max_concurrent must be >= 0, got %d", name, entry.MaxConcurrent)
		}
		credential.MaxConcurrent = entry.MaxConcurrent
		client.Keychain[name] = credential
	}

	authenticated := &AuthenticatedClient{Client: client}
	if c.RequestsPerMinute > 0 {
		// A burst above the allowance would let a client exceed it in its first minute.
		authenticated.limiter = rate.NewLimiter(rate.Limit(float64(c.RequestsPerMinute)/60), max(1, min(cfg.Server.RateLimits.BurstSize, c.RequestsPerMinute)))
	}
	return authenticated, nil
}

func resolveKeychainEntry(entry config.KeychainEntry, endpoint *config.EndpointConfig) (domain.ClientCredential, error) {
	var none domain.ClientCredential
	hasKey := entry.Key != "" || entry.KeyFile != ""
	switch {
	case endpoint == nil:
		return none, errors.New("no endpoint has this name")
	case hasKey == entry.Shared:
		return none, errors.New("set either a key or key_file, or shared: true")
	case entry.Shared && endpoint.Auth != nil && endpoint.Auth.ForwardClientKey:
		return none, errors.New("shared cannot be used with the endpoint's forward_client_key")
	case entry.Shared:
		return domain.ClientCredential{Shared: true}, nil
	case endpoint.Auth != nil && endpoint.Auth.Type == constants.AuthTypeBasic:
		return none, errors.New("a key cannot be used with basic auth; use shared: true")
	}
	if name := extraCredential(endpoint); name != "" {
		return none, fmt.Errorf("the endpoint's headers send %s to it as well, so requests would carry Olla's credential next to the client's key; remove it or use shared: true", name)
	}
	key, err := resolveClientSecret(entry.Key, entry.KeyFile)
	if err != nil {
		return none, err
	}
	return domain.ClientCredential{Key: key}, nil
}

// extraCredential names a header under the endpoint's headers that usually holds a
// credential and that the client's key does not replace.
func extraCredential(endpoint *config.EndpointConfig) string {
	replaced := constants.HeaderAuthorization
	if endpoint.Auth != nil && endpoint.Auth.Type == constants.AuthTypeAPIKey {
		replaced = cmp.Or(endpoint.Auth.Header, constants.HeaderXAPIKey)
	}
	for name := range endpoint.Headers {
		switch http.CanonicalHeaderKey(name) {
		case http.CanonicalHeaderKey(replaced):
		case constants.HeaderAuthorization, constants.HeaderProxyAuthorization, constants.HeaderXAuthToken,
			constants.HeaderCookie, constants.HeaderXAPIKey, "Api-Key", "X-Goog-Api-Key", "X-Access-Token":
			return name
		}
	}
	return ""
}

func resolveClientSecret(value, file string) (string, error) {
	var secret string
	var err error
	switch {
	case value != "" && file != "":
		return "", errors.New("key and key_file are both set; use exactly one")
	case file != "":
		secret, err = envresolver.ExpandWithFile("", file)
	case value != "":
		secret, err = envresolver.ExpandStrict(value)
	default:
		return "", errors.New("key or key_file is required")
	}
	if err != nil {
		return "", err
	}
	if !isPrintable(secret) {
		// Also what an HTTP header can carry.
		return "", errors.New("key must be printable ASCII without spaces")
	}
	if secret == "" {
		return "", errors.New("key resolved to an empty string")
	}
	return secret, nil
}

func isPrintable(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// Len returns the number of clients.
func (r *ClientRegistry) Len() int {
	return len(r.clients) + len(r.networks)
}

// Authenticate returns the client whose key the headers carry, or nil.
func (r *ClientRegistry) Authenticate(h http.Header) *AuthenticatedClient {
	key := util.ClientKey(h)
	if key == "" {
		return nil
	}
	return r.clients[sha256.Sum256([]byte(key))]
}

// Allow takes one request from the client's allowance. When none is left it returns
// false and how many seconds to wait.
func (c *AuthenticatedClient) Allow() (retryAfter int, ok bool) {
	if c.limiter == nil || c.limiter.Allow() {
		return 0, true
	}
	missing := max(0, 1-c.limiter.Tokens())
	return int(missing/float64(c.limiter.Limit())) + 1, false
}
