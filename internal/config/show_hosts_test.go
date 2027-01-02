package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"gopkg.in/yaml.v3"
)

// show_hosts was a bool and stays one; "limited" is the new step between yes and no.
func TestParse_ShowHosts(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]domain.HostView{
		"show_hosts: true":    {Access: domain.HostsFull, Named: true},
		"show_hosts: yes":     {Access: domain.HostsFull, Named: true},
		"show_hosts: full":    {Access: domain.HostsFull, Named: true},
		"show_hosts: false":   {Access: domain.HostsNone},
		"show_hosts: none":    {Access: domain.HostsNone},
		"show_hosts: limited": {Access: domain.HostsLimited},
	} {
		var client ClientConfig
		require.NoError(t, yaml.Unmarshal([]byte(text), &client), text)
		assert.True(t, client.ShowHosts.Said(), text)
		assert.Equal(t, want, client.ShowHosts.View(), text)
	}
}

// Unset means the full report of the hosts and nothing else: naming one of them for a request
// needs show_hosts: true.
func TestParse_ShowHostsUnset(t *testing.T) {
	t.Parallel()
	var client ClientConfig
	require.NoError(t, yaml.Unmarshal([]byte("name: alice\n"), &client))
	assert.False(t, client.ShowHosts.Said())
	assert.Equal(t, domain.HostView{Access: domain.HostsFull}, client.ShowHosts.View())
}

// Anything else is refused where it is written, not later.
func TestParse_ShowHostsWrong(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"show_hosts: maybe", "show_hosts: [true]", "show_hosts: {limited: yes}"} {
		var client ClientConfig
		assert.ErrorContains(t, yaml.Unmarshal([]byte(text), &client), "show_hosts must be true, false or", text)
	}
	// The refusal names every word that is taken, since the others are as good as those two.
	var client ClientConfig
	err := yaml.Unmarshal([]byte("show_hosts: maybe"), &client)
	for _, word := range []string{"yes", "no", "on", "off", "full", "none", "limited"} {
		assert.ErrorContains(t, err, word)
	}
}
