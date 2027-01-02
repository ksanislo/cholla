package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Clients that share limits name their group; those that say nothing stand alone.
func TestParse_LimitGroups(t *testing.T) {
	text := `
limit_groups:
  shared: {max_concurrent: 4, hosts: {gpu: 2}}
clients:
  - {name: alice, key: some-key-0123456789, limit_group: shared}
  - {name: bob, key: another-key-01234567}
`
	for what, parse := range map[string]func([]byte, string) (*Config, error){"start": Parse, "live": ParseLive} {
		cfg, err := parse([]byte(text), "test.yaml")
		require.NoError(t, err, what)
		assert.Equal(t, map[string]LimitGroupConfig{
			"shared": {MaxConcurrent: 4, Hosts: map[string]int{"gpu": 2}},
		}, cfg.LimitGroups, what)
		assert.Equal(t, "shared", cfg.Clients[0].LimitGroup, what)
		assert.Empty(t, cfg.Clients[1].LimitGroup, what)
	}
}

// A misspelt name of the setting is an unknown key, as everywhere under clients.
func TestParse_LimitGroupMisspelt(t *testing.T) {
	_, err := Parse([]byte("clients:\n  - {name: alice, key: some-key-0123456789, limit_grp: shared}\n"), "test.yaml")
	require.ErrorContains(t, err, "clients[0].limit_grp")
}
