package security

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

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
	// all has every client, those with a key and those known by their network.
	all []*AuthenticatedClient
}

// AuthenticatedClient is a recognised client and its request allowance.
type AuthenticatedClient struct {
	Client *domain.Client
	// allowance is shared with the earlier and later versions of the client, so that a change
	// of the configuration does not fill it up again.
	allowance *allowance
	// configured is what the config says about the endpoints beside the entries of listed. What
	// MayUseAll adds is no change of the client when an endpoint comes or goes.
	configured string
	listed     []string
	excluded   []string
	perMinute  int // 0 when unlimited
	burst      int
	// all is set for a client that may use every endpoint but those in excluded.
	all     bool
	keyless bool // known by its network
}

type allowance struct {
	limiter atomic.Pointer[rate.Limiter] // nil when unlimited
}

func (a *allowance) set(perMinute, burst int) {
	limit := rate.Limit(float64(perMinute) / 60)
	limiter := a.limiter.Load()
	switch {
	case perMinute <= 0:
		a.limiter.Store(nil)
	case limiter == nil:
		a.limiter.Store(rate.NewLimiter(limit, burst))
	default:
		limiter.SetLimit(limit)
		limiter.SetBurst(burst)
	}
}

// TakeOver makes r the successor of previous, which may be nil, as the set of clients of the
// given generation. From then on requests that came in through previous go by the clients in
// r: with their limits and keychains, and not at all where a client is missing. Call it once,
// before anybody uses r.
func (r *ClientRegistry) TakeOver(previous *ClientRegistry, generation uint64) {
	before := make(map[string]*AuthenticatedClient)
	if previous != nil {
		for _, client := range previous.all {
			before[client.Client.Name] = client
		}
	}
	for _, client := range r.all {
		client.Client.Generation = generation
		if old := before[client.Client.Name]; old != nil {
			client.allowance = old.allowance
			client.allowance.set(client.perMinute, client.burst)
			old.Client.Account().Update(client.Client)
			delete(before, client.Client.Name)
		}
	}
	for _, gone := range before {
		gone.Client.Account().Revoke()
	}
}

// NewClientRegistry resolves the configured clients, or returns nil when there are none.
// Errors name the client and endpoint but never a secret.
func NewClientRegistry(cfg *config.Config) (*ClientRegistry, error) {
	endpoints, err := endpointNames(cfg)
	if err != nil {
		return nil, err
	}
	// The groups are checked before the return for a setup with no clients, so that a name in
	// limit_groups is refused whichever it is.
	groups, err := limitGroups(cfg, endpoints)
	if err != nil {
		return nil, err
	}
	if len(cfg.Clients) == 0 {
		return nil, nil //nolint:nilnil // nil means client keys are not required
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

		if err := r.add(c, endpoints, cfg, groups); err != nil {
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

// endpointNames indexes the static endpoints by the name that a client's keychain uses. Only a
// client needs them set and unique, so a setup without clients keeps going with what it has.
func endpointNames(cfg *config.Config) (map[string]*config.EndpointConfig, error) {
	needNames := len(cfg.Clients) > 0
	endpoints := make(map[string]*config.EndpointConfig, len(cfg.Discovery.Static.Endpoints))
	for i := range cfg.Discovery.Static.Endpoints {
		ep := &cfg.Discovery.Static.Endpoints[i]
		if ep.Name == "" {
			if !needNames {
				continue
			}
			return nil, fmt.Errorf("discovery.static.endpoints[%d]: name is required when clients are configured", i)
		}
		if _, dup := endpoints[ep.Name]; dup {
			if !needNames {
				continue
			}
			return nil, fmt.Errorf("endpoint name %q is used twice; names must be unique when clients are configured", ep.Name)
		}
		endpoints[ep.Name] = ep
	}
	return endpoints, nil
}

func (r *ClientRegistry) addViewer(file string) error {
	key, err := resolveClientSecret("", file)
	if err != nil {
		return err
	}
	if len(key) < minClientKeyLength {
		return fmt.Errorf("key must be at least %d characters", minClientKeyLength)
	}
	hash := hashKey(key)
	if client, dup := r.clients[hash]; dup {
		return fmt.Errorf("key is the same as client %q's; it must be one of its own", client.Client.Name)
	}
	r.viewer = &hash
	return nil
}

// IsViewer reports whether keys, the values of the viewer key header, are the one viewer
// key. More than one value means that somebody added to what the proxy sent.
func (r *ClientRegistry) IsViewer(keys []string) bool {
	return r.viewer != nil && len(keys) == 1 && hashKey(keys[0]) == *r.viewer
}

func (r *ClientRegistry) add(c *config.ClientConfig, endpoints map[string]*config.EndpointConfig, cfg *config.Config, groups map[string]*domain.LimitGroup) error {
	client, err := newAuthenticatedClient(c, endpoints, cfg, groups)
	if err != nil {
		return err
	}
	if len(c.TrustedNetworks) > 0 {
		// Without a key there is nobody that the operator could have allowed the hosts for,
		// so not even the whole report is shown.
		client.Client.Hosts = domain.HostView{}
		return r.addNetworks(c, client)
	}
	if c.AcceptWrongKey {
		return errors.New("accept_wrong_key only matters together with trusted_networks")
	}
	hash, err := resolveClientKey(c)
	if err != nil {
		return err
	}
	if other, dup := r.clients[hash]; dup {
		return fmt.Errorf("key is the same as client %q's", other.Client.Name)
	}
	r.clients[hash] = client
	r.all = append(r.all, client)
	return nil
}

// resolveClientKey returns the hash of the key that c is recognised by.
func resolveClientKey(c *config.ClientConfig) (hash [sha256.Size]byte, err error) {
	if c.KeyHash != "" {
		if c.Key != "" || c.KeyFile != "" {
			return hash, errors.New("key_hash takes the place of key and key_file; use exactly one")
		}
		return parseKeyHash(c.KeyHash)
	}
	key, err := resolveClientSecret(c.Key, c.KeyFile)
	if err != nil {
		return hash, err
	}
	if len(key) < minClientKeyLength {
		return hash, fmt.Errorf("key must be at least %d characters", minClientKeyLength)
	}
	return hashKey(key), nil
}

// limitGroups checks every configured group and gives each one the limits to count. A host name
// that no endpoint has would otherwise limit nobody, and look as if it did. A group that no
// client names is left alone: it limits nobody, and may be there for the clients to come.
func limitGroups(cfg *config.Config, endpoints map[string]*config.EndpointConfig) (map[string]*domain.LimitGroup, error) {
	if len(cfg.LimitGroups) == 0 {
		return nil, nil
	}
	groups := make(map[string]*domain.LimitGroup, len(cfg.LimitGroups))
	for _, name := range slices.Sorted(maps.Keys(cfg.LimitGroups)) {
		limit := cfg.LimitGroups[name]
		if limit.MaxConcurrent < 0 {
			return nil, fmt.Errorf("limit_groups %q: max_concurrent must be >= 0, got %d", name, limit.MaxConcurrent)
		}
		for _, host := range slices.Sorted(maps.Keys(limit.Hosts)) {
			if limit.Hosts[host] < 0 {
				return nil, fmt.Errorf("limit_groups %q: hosts %q: max_concurrent must be >= 0, got %d", name, host, limit.Hosts[host])
			}
			if endpoints[host] == nil {
				return nil, fmt.Errorf("limit_groups %q: hosts %q: no endpoint has this name", name, host)
			}
		}
		groups[name] = &domain.LimitGroup{Name: name, MaxConcurrent: limit.MaxConcurrent, Hosts: limit.Hosts}
	}
	return groups, nil
}

// groupOf returns the limits that c shares with the others of its name.
func groupOf(c *config.ClientConfig, groups map[string]*domain.LimitGroup) (*domain.LimitGroup, error) {
	if c.LimitGroup == "" {
		return nil, nil
	}
	group, ok := groups[c.LimitGroup]
	if !ok {
		return nil, fmt.Errorf("limit_group %q: no limit_groups has this name", c.LimitGroup)
	}
	return group, nil
}

// newAuthenticatedClient checks everything about a client but how it is recognised.
func newAuthenticatedClient(c *config.ClientConfig, endpoints map[string]*config.EndpointConfig, cfg *config.Config, groups map[string]*domain.LimitGroup) (*AuthenticatedClient, error) {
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

	highest := cfg.HighestRank(c)
	group, err := groupOf(c, groups)
	if err != nil {
		return nil, err
	}
	client := &domain.Client{
		Name:     c.Name,
		MaxRank:  &highest,
		Keychain: make(map[string]domain.ClientCredential, len(c.Keychain)),

		MaxConcurrent: c.MaxConcurrent,
		LeaveFree:     c.LeaveFree,
		SwapProtect:   c.SwapProtect,
		OrBetter:      c.TakesBetter(),
		UsualMaxRank:  c.MaxRank == nil,
		AnyModel:      c.AnyModel,
		AllowAllPaths: c.AllowAllPaths,
		Hosts:         c.ShowHosts.View(),
		Group:         group,
	}
	if err := fillKeychain(client.Keychain, c, endpoints); err != nil {
		return nil, err
	}

	domain.NewClientAccount(client)
	authenticated := &AuthenticatedClient{
		Client: client, allowance: &allowance{}, perMinute: c.RequestsPerMinute,
		all: c.MayUseAll(), keyless: len(c.TrustedNetworks) > 0,
		// A burst above the allowance would let a client exceed it in its first minute.
		burst: max(1, min(cfg.Server.RateLimits.BurstSize, c.RequestsPerMinute)),
	}
	authenticated.configured = fmt.Sprintf(" all %t", authenticated.all)
	for _, name := range slices.Sorted(maps.Keys(c.Keychain)) {
		if c.Keychain[name].Excluded {
			authenticated.configured += fmt.Sprintf(" not %q", name)
			authenticated.excluded = append(authenticated.excluded, name)
			continue
		}
		authenticated.listed = append(authenticated.listed, name)
	}
	authenticated.allowance.set(authenticated.perMinute, authenticated.burst)
	return authenticated, nil
}

// fillKeychain gives keychain an entry for every endpoint that c may use. With MayUseAll these
// are the ones of now: a set with another endpoint has a registry of its own.
func fillKeychain(keychain map[string]domain.ClientCredential, c *config.ClientConfig, endpoints map[string]*config.EndpointConfig) error {
	all := c.MayUseAll()
	if c.Hosts != "" && c.Hosts != config.AllHosts {
		return fmt.Errorf("hosts can only be %q; for certain endpoints list them in the keychain", config.AllHosts)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Keychain)) {
		entry := c.Keychain[name]
		switch {
		case endpoints[name] == nil && strings.Contains(name, ":"):
			// As in {gpu:secret} without the space.
			return errors.New("keychain: no endpoint has the name of an entry with a colon in it; is a space missing after it?")
		case endpoints[name] == nil:
			return fmt.Errorf("keychain endpoint %q: no endpoint has this name", name)
		case entry.MaxConcurrent < 0:
			return fmt.Errorf("keychain endpoint %q: max_concurrent must be >= 0, got %d", name, entry.MaxConcurrent)
		case entry.Excluded && !all:
			return fmt.Errorf("keychain endpoint %q: excluded needs hosts: all; without it, leave the entry out", name)
		case entry.Excluded && entry != (config.KeychainEntry{Excluded: true}):
			return fmt.Errorf("keychain endpoint %q: excluded cannot have other settings beside it", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(endpoints)) {
		entry, may := c.Entry(name)
		if !may {
			continue
		}
		// Also for an entry that has only a limit: nobody wrote shared there either.
		if entry.Shared && !c.Keychain[name].Shared && forwardsKeys(endpoints[name]) {
			return fmt.Errorf("it may use all endpoints, but endpoint %q has forward_client_key and so no auth of its own; with hosts: all, give the client a key for it in its keychain, or excluded: true there", name)
		}
		credential, err := resolveKeychainEntry(entry, endpoints[name])
		if err != nil {
			return fmt.Errorf("keychain endpoint %q: %w", name, err)
		}
		credential.MaxConcurrent = entry.MaxConcurrent
		keychain[name] = credential
	}
	return nil
}

func forwardsKeys(endpoint *config.EndpointConfig) bool {
	return endpoint.Auth != nil && endpoint.Auth.ForwardClientKey
}

func resolveKeychainEntry(entry config.KeychainEntry, endpoint *config.EndpointConfig) (domain.ClientCredential, error) {
	var none domain.ClientCredential
	hasKey := entry.Key != "" || entry.KeyFile != ""
	switch {
	case hasKey == entry.Shared:
		return none, errors.New("set either a key or key_file, or shared: true")
	case entry.Shared && forwardsKeys(endpoint):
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
		return "", errors.New("key, key_hash or key_file is required")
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

// AllHostsAccess is about a client that may use every endpoint, also those added later.
type AllHostsAccess struct {
	Excluded []string // but for these
	NoKey    bool     // whoever is on its trusted networks is that client
}

// String is the message for the log and --validate-config.
func (a AllHostsAccess) String() string {
	if a.NoKey {
		return "Client may use all endpoints WITHOUT A KEY, also those added later"
	}
	return "Client may use all endpoints, also those added later"
}

// AllHosts returns the clients that may use every endpoint, by name.
func (r *ClientRegistry) AllHosts() map[string]AllHostsAccess {
	clients := make(map[string]AllHostsAccess)
	for _, client := range r.all {
		if client.all {
			clients[client.Client.Name] = AllHostsAccess{Excluded: client.excluded, NoKey: client.keyless}
		}
	}
	return clients
}

// Authenticate returns the client whose key the headers carry, or nil.
func (r *ClientRegistry) Authenticate(h http.Header) *AuthenticatedClient {
	key := util.ClientKey(h)
	if key == "" {
		return nil
	}
	client := r.clients[hashKey(key)]
	if client != nil && client.Client.Removed() {
		return nil // while a change is being applied, r may no longer be the present one
	}
	return client
}

// Allow takes one request from the client's allowance. When none is left it returns
// false and how many seconds to wait.
func (c *AuthenticatedClient) Allow() (retryAfter int, ok bool) {
	limiter := c.allowance.limiter.Load()
	if limiter == nil || limiter.Allow() {
		return 0, true
	}
	missing := max(0, 1-limiter.Tokens())
	return int(missing/float64(limiter.Limit())) + 1, false
}

// Changes compares r with previous, which may be nil, and names the clients that were added,
// changed and removed. same is true if there is no difference at all, the viewer key included.
func (r *ClientRegistry) Changes(previous *ClientRegistry) (added, changed, removed []string, same bool) {
	before := make(map[string]string)
	if previous != nil {
		before = previous.descriptions()
	}
	for name, description := range r.descriptions() {
		old, known := before[name]
		delete(before, name)
		switch {
		case !known:
			added = append(added, name)
		case old != description:
			changed = append(changed, name)
		}
	}
	for name := range before {
		removed = append(removed, name)
	}
	slices.Sort(added)
	slices.Sort(changed)
	slices.Sort(removed)
	sameViewer := previous != nil && (r.viewer == nil) == (previous.viewer == nil) && (r.viewer == nil || *r.viewer == *previous.viewer)
	return added, changed, removed, sameViewer && len(added)+len(changed)+len(removed) == 0
}

// descriptions tells, by the names of the clients, all that makes a difference about them. It
// holds hashes in the place of keys.
func (r *ClientRegistry) descriptions() map[string]string {
	described := make(map[string]string, len(r.all))
	for _, client := range r.all {
		described[client.Client.Name] = client.describe()
	}
	for hash, client := range r.clients {
		described[client.Client.Name] += fmt.Sprintf(" key %x", hash)
	}
	for i := range r.networks {
		described[r.networks[i].client.Client.Name] += fmt.Sprintf(" networks %v %t", r.networks[i].networks, r.networks[i].acceptWrongKey)
	}
	return described
}

func (c *AuthenticatedClient) describe() string {
	var text strings.Builder
	client := c.Client
	fmt.Fprintf(&text, "%d %d %d %d %q %t %t %s %t", c.perMinute, c.burst, client.MaxConcurrent, client.LeaveFree, client.AnyModel,
		client.OrBetter, client.AllowAllPaths, client.Hosts.Access, client.Hosts.Named)
	if client.MaxRank != nil {
		fmt.Fprintf(&text, " rank %d %t", *client.MaxRank, client.UsualMaxRank)
	}
	if client.SwapProtect != nil {
		fmt.Fprintf(&text, " protect %d", *client.SwapProtect)
	}
	if group := client.Group; group != nil {
		// The limits of the group are counted with the others of it, so a change here matters.
		fmt.Fprintf(&text, " group %q %d %v", group.Name, group.MaxConcurrent, group.Hosts)
	}
	text.WriteString(c.configured)
	for _, name := range c.listed {
		credential := client.Keychain[name]
		fmt.Fprintf(&text, " %q %x %d %t", name, hashKey(credential.Key), credential.MaxConcurrent, credential.Shared)
	}
	return text.String()
}
