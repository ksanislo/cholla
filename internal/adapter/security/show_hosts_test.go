package security

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// What each show_hosts gives its client: nothing was written before, and the full report is now
// what an unset one gets.
func TestNewClientRegistry_ShowHosts(t *testing.T) {
	for name, tt := range map[string]struct {
		wrote config.ShowHosts
		want  domain.HostView
	}{
		"unset":   {want: domain.HostView{Access: domain.HostsFull}},
		"true":    {wrote: config.ShowHostsFor(domain.HostView{Access: domain.HostsFull, Named: true}), want: domain.HostView{Access: domain.HostsFull, Named: true}},
		"limited": {wrote: config.ShowHostsFor(domain.HostView{Access: domain.HostsLimited}), want: domain.HostView{Access: domain.HostsLimited}},
		"false":   {wrote: config.ShowHostsFor(domain.HostView{Access: domain.HostsNone}), want: domain.HostView{Access: domain.HostsNone}},
	} {
		t.Run(name, func(t *testing.T) {
			client := config.ClientConfig{Name: "alice", Key: testClientKey}
			client.ShowHosts = tt.wrote
			registry, err := NewClientRegistry(clientsConfig(client))
			require.NoError(t, err)
			assert.Equal(t, tt.want, registry.all[0].Client.Hosts, name)
		})
	}

	// A change of the level takes effect while running, where the clients' own settings do.
	before, err := NewClientRegistry(clientsConfig(config.ClientConfig{Name: "alice", Key: testClientKey}))
	require.NoError(t, err)
	later := config.ClientConfig{Name: "alice", Key: testClientKey}
	later.ShowHosts = config.ShowHostsFor(domain.HostView{Access: domain.HostsLimited})
	after, err := NewClientRegistry(clientsConfig(later))
	require.NoError(t, err)
	added, changed, removed, same := after.Changes(before)
	assert.False(t, same)
	assert.Empty(t, added)
	assert.Empty(t, removed)
	assert.Equal(t, []string{"alice"}, changed)
}

// Without a key there is nobody that the operator could have allowed the hosts for.
func TestNewClientRegistry_ShowHostsTrustedNetworks(t *testing.T) {
	t.Parallel()
	home := config.ClientConfig{Name: "home", TrustedNetworks: []string{"192.0.2.0/24"}}
	registry, err := NewClientRegistry(clientsConfig(home))
	require.NoError(t, err)
	assert.Equal(t, domain.HostView{}, registry.all[0].Client.Hosts)
}
