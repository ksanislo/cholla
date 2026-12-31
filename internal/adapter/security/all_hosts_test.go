package security

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func allHostsRegistry(t *testing.T, endpoints []config.EndpointConfig, clients ...config.ClientConfig) *ClientRegistry {
	t.Helper()
	cfg := clientsConfig(clients...)
	cfg.Discovery.Static.Endpoints = endpoints
	r, err := NewClientRegistry(cfg)
	require.NoError(t, err)
	return r
}

func TestAllHosts_Keychain(t *testing.T) {
	r, err := NewClientRegistry(withForwards(clientsConfig(
		config.ClientConfig{Name: "all", Key: testClientKey, Hosts: config.AllHosts, Keychain: map[string]config.KeychainEntry{
			"bearer": {Key: "own-key"}, "open": {MaxConcurrent: 2}, "basic": {Excluded: true}, "forwards": {Key: "forwarded", MaxConcurrent: 1},
		}},
		config.ClientConfig{Name: "lan", TrustedNetworks: []string{"192.0.2.0/24"}, Hosts: config.AllHosts, Keychain: map[string]config.KeychainEntry{"forwards": {Excluded: true}}},
		config.ClientConfig{Name: "list", Key: testClientKey + "2", Keychain: map[string]config.KeychainEntry{"open": {Shared: true}}},
		config.ClientConfig{Name: "empty", Key: testClientKey + "3", Keychain: map[string]config.KeychainEntry{}},
	)))
	require.NoError(t, err)
	shared := domain.ClientCredential{Shared: true}
	assert.Equal(t, map[string]domain.ClientCredential{
		"bearer": {Key: "own-key"}, "open": {Shared: true, MaxConcurrent: 2}, "forwards": {Key: "forwarded", MaxConcurrent: 1},
		"own-header": shared, "replaced": shared, "replaced-key": shared,
	}, r.all[0].Client.Keychain)
	assert.Equal(t, []string{"basic", "bearer", "open", "own-header", "replaced", "replaced-key"}, slices.Sorted(maps.Keys(r.all[1].Client.Keychain)))
	assert.Equal(t, map[string]domain.ClientCredential{"open": shared}, r.all[2].Client.Keychain, "a list is all that there is")
	assert.Empty(t, r.all[3].Client.Keychain)
	assert.Equal(t, map[string]AllHostsAccess{"all": {Excluded: []string{"basic"}}, "lan": {Excluded: []string{"forwards"}, NoKey: true}}, r.AllHosts())

	short := registry(t, config.ClientConfig{Name: "short", Key: testClientKey}, config.ClientConfig{Name: "long", Key: testClientKey + "2", Hosts: config.AllHosts},
		config.ClientConfig{Name: "none", Key: testClientKey + "3", Keychain: map[string]config.KeychainEntry{}})
	assert.Len(t, short.all[0].Client.Keychain, 6, "a name and a key are enough")
	assert.Equal(t, short.all[1].Client.Keychain, short.all[0].Client.Keychain)
	assert.Empty(t, short.all[2].Client.Keychain)
	assert.Equal(t, map[string]AllHostsAccess{"short": {}, "long": {}}, short.AllHosts())
}

func TestAllHosts_EndpointsChange(t *testing.T) {
	clients := func(keychain map[string]config.KeychainEntry) []config.ClientConfig {
		return []config.ClientConfig{
			{Name: "all", Key: testClientKey, Hosts: config.AllHosts, Keychain: keychain},
			{Name: "list", Key: testClientKey + "2", Keychain: map[string]config.KeychainEntry{"a": {Shared: true}}},
		}
	}
	a, b := config.EndpointConfig{Name: "a"}, config.EndpointConfig{Name: "b"}
	first := allHostsRegistry(t, []config.EndpointConfig{a}, clients(nil)...)
	early := first.all[0].Client
	second := allHostsRegistry(t, []config.EndpointConfig{a, b}, clients(nil)...)
	added, changed, removed, _ := second.Changes(first)
	assert.Empty(t, slices.Concat(added, changed, removed), "only the endpoints have changed")
	second.TakeOver(first, 1)

	present := func(name string, since uint64) *domain.Endpoint {
		return &domain.Endpoint{Name: name, Since: since, Availability: &domain.Availability{}}
	}
	onA, onB := present("a", 0), present("b", 1)
	all, list := second.all[0].Client, second.all[1].Client
	assert.True(t, all.Allows(onA) && all.Allows(onB))
	assert.True(t, list.Allows(onA) && !list.Allows(onB))
	assert.True(t, early.Allows(onA))
	assert.False(t, early.Allows(onB), "the request came before the endpoint")

	// Another machine takes the name of a.
	onA.Availability.Remove()
	third := allHostsRegistry(t, []config.EndpointConfig{a, b}, clients(nil)...)
	third.TakeOver(second, 2)
	another := present("a", 2)
	assert.False(t, early.Allows(onA) || early.Allows(another) || all.Allows(onA) || all.Allows(another))
	assert.True(t, all.Allows(onB) && third.all[0].Client.Allows(another))

	fourth := allHostsRegistry(t, []config.EndpointConfig{a, b}, clients(map[string]config.KeychainEntry{"b": {Excluded: true}})...)
	_, changed, _, same := fourth.Changes(third)
	assert.Equal(t, []string{"all"}, changed)
	assert.False(t, same)
	fourth.TakeOver(third, 3)
	assert.False(t, all.Allows(onB), "also for requests that are here already")

	fifth := allHostsRegistry(t, []config.EndpointConfig{a, b}, config.ClientConfig{Name: "all", Key: testClientKey,
		Keychain: map[string]config.KeychainEntry{"a": {Shared: true}, "b": {Shared: true}}}, clients(nil)[1])
	_, changed, _, _ = fifth.Changes(third)
	assert.Equal(t, []string{"all"}, changed, "a list of all is something else")
}
