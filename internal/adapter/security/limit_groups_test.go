package security

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// Several keys of one side share the limits of their group, and a client may stay outside it.
func TestNewClientRegistry_LimitGroups(t *testing.T) {
	grouped := func(alice, bob string) *config.Config {
		cfg := clientsConfig(
			config.ClientConfig{Name: "alice", Key: testClientKey, LimitGroup: alice},
			config.ClientConfig{Name: "bob", Key: testClientKey + "x", LimitGroup: bob},
			config.ClientConfig{Name: "voice", Key: testClientKey + "y"},
		)
		cfg.LimitGroups = map[string]config.LimitGroupConfig{"shared": {MaxConcurrent: 4, Hosts: map[string]int{"open": 2}}}
		return cfg
	}

	t.Run("shared", func(t *testing.T) {
		registry, err := NewClientRegistry(grouped("shared", "shared"))
		require.NoError(t, err)
		for _, client := range registry.all {
			switch client.Client.Name {
			case "alice", "bob":
				assert.Equal(t, &domain.LimitGroup{Name: "shared", MaxConcurrent: 4, Hosts: map[string]int{"open": 2}}, client.Client.Group, client.Client.Name)
			case "voice":
				assert.Nil(t, client.Client.Group, "it stays outside the group")
			}
		}
	})

	for name, tt := range map[string]struct {
		groups map[string]config.LimitGroupConfig
		alice  string
		want   []string
	}{
		"no such group":    {alice: "nowhere", want: []string{`limit_group "nowhere"`, "no limit_groups has this name"}},
		"no such host":     {groups: map[string]config.LimitGroupConfig{"shared": {Hosts: map[string]int{"nowhere": 2}}}, alice: "shared", want: []string{`limit_groups "shared"`, `"nowhere"`, "no endpoint has this name"}},
		"negative limit":   {groups: map[string]config.LimitGroupConfig{"shared": {MaxConcurrent: -1}}, alice: "shared", want: []string{`limit_groups "shared"`, "max_concurrent must be >= 0"}},
		"negative on host": {groups: map[string]config.LimitGroupConfig{"shared": {Hosts: map[string]int{"open": -1}}}, alice: "shared", want: []string{`"open"`, "must be >= 0"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := grouped(tt.alice, tt.alice)
			if tt.groups != nil {
				cfg.LimitGroups = tt.groups
			}
			_, err := NewClientRegistry(cfg)
			require.Error(t, err)
			for _, want := range tt.want {
				assert.ErrorContains(t, err, want)
			}
		})
	}

	// A group is checked even with no clients, since its host names are the operator's own.
	t.Run("with no clients", func(t *testing.T) {
		cfg := clientsConfig()
		cfg.LimitGroups = map[string]config.LimitGroupConfig{"shared": {Hosts: map[string]int{"nowhere": 2}}}
		_, err := NewClientRegistry(cfg)
		require.Error(t, err)
		assert.ErrorContains(t, err, `limit_groups "shared"`)

		cfg.LimitGroups = map[string]config.LimitGroupConfig{"orphan": {MaxConcurrent: 4, Hosts: map[string]int{"open": 2}}}
		registry, err := NewClientRegistry(cfg)
		require.NoError(t, err, "a group that no client is in limits nobody")
		assert.Nil(t, registry)
	})

	// A change of a group is a change of the clients that are in it, so that it takes effect
	// while running where their own settings do.
	t.Run("a change is noticed", func(t *testing.T) {
		cfg := grouped("shared", "shared")
		before, err := NewClientRegistry(cfg)
		require.NoError(t, err)
		cfg.LimitGroups["shared"] = config.LimitGroupConfig{MaxConcurrent: 6}
		after, err := NewClientRegistry(cfg)
		require.NoError(t, err)
		added, changed, removed, same := after.Changes(before)
		assert.False(t, same)
		assert.Empty(t, added)
		assert.Empty(t, removed)
		assert.ElementsMatch(t, []string{"alice", "bob"}, changed, "those in the group")
	})
}
