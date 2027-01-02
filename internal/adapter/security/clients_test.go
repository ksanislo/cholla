package security

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
)

const testClientKey = "client-secret-0123456789"

func clientsConfig(clients ...config.ClientConfig) *config.Config {
	cfg := &config.Config{Clients: clients}
	cfg.Server.RateLimits.BurstSize = 50
	cfg.Proxy.RankRouting.BodyField = "priority"
	cfg.Discovery.Static.Endpoints = []config.EndpointConfig{
		{Name: "open"},
		{Name: "bearer", Auth: &config.AuthConfig{Type: "bearer", Token: "own"}},
		{Name: "basic", Auth: &config.AuthConfig{Type: "basic", Username: "u", Password: "p"}},
		{Name: "own-header", Headers: map[string]string{"x-api-key": "own"}},
		{Name: "replaced", Headers: map[string]string{"authorization": "own", "X-Team": "a"}},
		{Name: "replaced-key", Auth: &config.AuthConfig{Type: "api_key", Key: "own"}, Headers: map[string]string{"X-API-Key": "own"}},
	}
	return cfg
}

// withForwards adds an endpoint that has no auth for a client that may use all of them.
func withForwards(cfg *config.Config) *config.Config {
	cfg.Discovery.Static.Endpoints = append(cfg.Discovery.Static.Endpoints,
		config.EndpointConfig{Name: "forwards", Auth: &config.AuthConfig{Type: "bearer", Token: "own", ForwardClientKey: true}})
	return cfg
}

func TestNewClientRegistry_Errors(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	rank, badRank := 3, 10

	with := func(entry config.KeychainEntry, endpoint string) config.ClientConfig {
		return config.ClientConfig{Name: "alice", Key: testClientKey, Keychain: map[string]config.KeychainEntry{endpoint: entry}}
	}
	all := func(keychain map[string]config.KeychainEntry) config.ClientConfig {
		keychain["forwards"] = config.KeychainEntry{Excluded: true}
		return config.ClientConfig{Name: "alice", Key: testClientKey, Hosts: config.AllHosts, Keychain: keychain}
	}
	for name, tt := range map[string]struct {
		want    []string
		clients []config.ClientConfig
	}{
		"no name":           {[]string{"clients[0]", "name"}, []config.ClientConfig{{Key: testClientKey}}},
		"name with a space": {[]string{"clients[0]", "name"}, []config.ClientConfig{{Name: "a b", Key: testClientKey}}},
		"name twice":        {[]string{`"Alice"`, "twice"}, []config.ClientConfig{{Name: "alice", Key: testClientKey}, {Name: "Alice", Key: testClientKey + "x"}}},
		"no key":            {[]string{`"alice"`, "required"}, []config.ClientConfig{{Name: "alice"}}},
		"short key":         {[]string{`"alice"`, "16"}, []config.ClientConfig{{Name: "alice", Key: "secret-15-chars"}}},
		"key twice":         {[]string{`"bob"`, `"alice"`}, []config.ClientConfig{{Name: "alice", Key: testClientKey}, {Name: "bob", Key: testClientKey}}},
		"key and file":      {[]string{`"alice"`, "both"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, KeyFile: empty}}},
		"empty file":        {[]string{`"alice"`}, []config.ClientConfig{{Name: "alice", KeyFile: empty}}},
		"unset variable":    {[]string{`"alice"`, "not set"}, []config.ClientConfig{{Name: "alice", Key: "${OLLA_TEST_UNSET}"}}},
		"key with a space":  {[]string{`"alice"`, "printable"}, []config.ClientConfig{{Name: "alice", Key: "client-secret 0123456789"}}},
		"max_rank":          {[]string{`"alice"`, "max_rank"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, MaxRank: &badRank}}},
		"negative limit":    {[]string{`"alice"`, "requests_per_minute"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, MaxRank: &rank, RequestsPerMinute: -1}}},
		"unknown endpoint":  {[]string{`"alice"`, `"nowhere"`}, []config.ClientConfig{with(config.KeychainEntry{Shared: true}, "nowhere")}},
		"empty entry":       {[]string{`"alice"`, `"open"`, "either"}, []config.ClientConfig{with(config.KeychainEntry{}, "open")}},
		"key and shared":    {[]string{`"alice"`, `"open"`, "either"}, []config.ClientConfig{with(config.KeychainEntry{Key: "host-secret", Shared: true}, "open")}},
		"entry key twice":   {[]string{`"alice"`, `"open"`, "both"}, []config.ClientConfig{with(config.KeychainEntry{Key: "host-secret", KeyFile: empty}, "open")}},
		"key on basic auth": {[]string{`"alice"`, `"basic"`}, []config.ClientConfig{with(config.KeychainEntry{Key: "host-secret"}, "basic")}},
		"second credential": {[]string{`"alice"`, `"own-header"`, "x-api-key"}, []config.ClientConfig{with(config.KeychainEntry{Key: "host-secret"}, "own-header")}},
		"excluded alone":    {[]string{`"alice"`, `"open"`, "hosts: all"}, []config.ClientConfig{with(config.KeychainEntry{Excluded: true}, "open")}},
		"other hosts":       {[]string{`"alice"`, `"all"`}, []config.ClientConfig{{Name: "alice", Key: testClientKey, Hosts: "secret-host"}}},
		"all but forwards":  {[]string{`"alice"`, `"forwards"`, "excluded"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, Hosts: "all"}}},
		"no list, forwards": {[]string{`"alice"`, `"forwards"`, "excluded"}, []config.ClientConfig{{Name: "alice", Key: testClientKey}}},
		"excluded and more": {[]string{`"alice"`, `"open"`, "beside"}, []config.ClientConfig{all(map[string]config.KeychainEntry{"open": {Excluded: true, Shared: true}})}},
		"excluded nothing":  {[]string{`"alice"`, `"nowhere"`}, []config.ClientConfig{all(map[string]config.KeychainEntry{"nowhere": {Excluded: true}})}},
		"limit, forwards":   {[]string{`"alice"`, `"forwards"`, "it may use all endpoints", "give the client a key"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, Hosts: "all", Keychain: map[string]config.KeychainEntry{"forwards": {MaxConcurrent: 1}}}}},
		"shared, forwards":  {[]string{`"alice"`, `"forwards"`, "shared cannot be used"}, []config.ClientConfig{{Name: "alice", Key: testClientKey, Hosts: "all", Keychain: map[string]config.KeychainEntry{"forwards": {Shared: true}}}}},
		"all, empty entry":  {[]string{`"alice"`, `"open"`, "either"}, []config.ClientConfig{all(map[string]config.KeychainEntry{"open": {}})}},
		"shared forwards":   {[]string{`"alice"`, `"forwards"`}, []config.ClientConfig{with(config.KeychainEntry{Shared: true}, "forwards")}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := clientsConfig(tt.clients...)
			if tt.clients[0].Keychain != nil || slices.Contains(tt.want, `"forwards"`) {
				cfg = withForwards(cfg)
			}
			_, err := NewClientRegistry(cfg)
			require.Error(t, err)
			for _, want := range tt.want {
				assert.ErrorContains(t, err, want)
			}
			assert.NotContains(t, err.Error(), "secret")
		})
	}

	for name, endpoints := range map[string][]config.EndpointConfig{
		"unnamed endpoint": {{}}, "endpoint name twice": {{Name: "a"}, {Name: "a"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := clientsConfig(config.ClientConfig{Name: "alice", Key: testClientKey})
			cfg.Discovery.Static.Endpoints = endpoints
			_, err := NewClientRegistry(cfg)
			assert.ErrorContains(t, err, "name")
			cfg.Clients = nil
			registry, err := NewClientRegistry(cfg)
			require.NoError(t, err, "without clients any endpoint names still work")
			assert.Nil(t, registry)
		})
	}
}

func TestClientRegistry_Authenticate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(file, []byte("bob-secret-0123456789\n"), 0o600))
	t.Setenv("OLLA_TEST_KEY", testClientKey)
	t.Setenv("OLLA_TEST_HOST_KEY", "host-key")

	registry, err := NewClientRegistry(withForwards(clientsConfig(
		config.ClientConfig{Name: "alice", Key: "${OLLA_TEST_KEY}", Keychain: map[string]config.KeychainEntry{
			"bearer": {Key: "${OLLA_TEST_HOST_KEY}"}, "basic": {Shared: true}, "forwards": {Key: "k"},
		}},
		config.ClientConfig{Name: "bob", KeyFile: file, Keychain: map[string]config.KeychainEntry{}},
	)))
	require.NoError(t, err)

	for name, tt := range map[string]struct {
		header http.Header
		want   string
	}{
		"bearer":                  {http.Header{"Authorization": {"Bearer " + testClientKey}}, "alice"},
		"lower-case scheme":       {http.Header{"Authorization": {"bearer " + testClientKey}}, "alice"},
		"x-api-key":               {http.Header{"X-Api-Key": {"bob-secret-0123456789"}}, "bob"},
		"bearer before x-api-key": {http.Header{"Authorization": {"Bearer " + testClientKey}, "X-Api-Key": {"bob-secret-0123456789"}}, "alice"},
		"x-api-key beside basic":  {http.Header{"Authorization": {"Basic dTpw"}, "X-Api-Key": {testClientKey}}, "alice"},
		"wrong":                   {http.Header{"Authorization": {"Bearer nope"}}, ""},
		"a host's key":            {http.Header{"Authorization": {"Bearer host-key"}}, ""},
		"no scheme":               {http.Header{"Authorization": {testClientKey}}, ""},
		"empty":                   {http.Header{"Authorization": {"Bearer "}}, ""},
		"none":                    {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := registry.Authenticate(tt.header)
			if tt.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.Client.Name)
		})
	}

	keychain := registry.Authenticate(http.Header{"X-Api-Key": {testClientKey}}).Client.Keychain
	assert.Equal(t, "host-key", keychain["bearer"].Key)
	assert.True(t, keychain["basic"].Shared)
	assert.NotContains(t, keychain, "open")
}

func TestAuthenticatedClient_Allow(t *testing.T) {
	registry, err := NewClientRegistry(clientsConfig(
		config.ClientConfig{Name: "limited", Key: testClientKey, RequestsPerMinute: 2},
		config.ClientConfig{Name: "free", Key: testClientKey + "x"},
	))
	require.NoError(t, err)

	limited := registry.Authenticate(http.Header{"X-Api-Key": {testClientKey}})
	for range 2 {
		_, ok := limited.Allow()
		assert.True(t, ok)
	}
	wait, ok := limited.Allow()
	assert.False(t, ok)
	assert.InDelta(t, 30, wait, 1)

	free := registry.Authenticate(http.Header{"X-Api-Key": {testClientKey + "x"}})
	for range 200 {
		_, ok := free.Allow()
		require.True(t, ok)
	}
}

func TestNewClientRegistry_CredentialHeaders(t *testing.T) {
	own := config.KeychainEntry{Key: "host-secret"}
	_, err := NewClientRegistry(clientsConfig(config.ClientConfig{Name: "alice", Key: testClientKey, Keychain: map[string]config.KeychainEntry{
		"own-header": {Shared: true}, "replaced": own, "replaced-key": own,
	}}))
	require.NoError(t, err)
}

func TestNewClientRegistry_MaxRankNeedsACarrier(t *testing.T) {
	rank := 3
	cfg := clientsConfig(config.ClientConfig{Name: "alice", Key: testClientKey, MaxRank: &rank})
	cfg.Proxy.RankRouting = config.RankRoutingConfig{Headers: []string{""}}
	_, err := NewClientRegistry(cfg)
	require.ErrorContains(t, err, "max_rank")
	cfg.Proxy.RankRouting.Headers = []string{"X-Rank"}
	_, err = NewClientRegistry(cfg)
	require.NoError(t, err)
}
