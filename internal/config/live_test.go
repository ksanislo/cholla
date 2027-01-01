package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const liveConfig = `
server: {port: 40199}
dashboard: {viewer_key_file: /keys/viewer}
discovery:
  static:
    endpoints:
      - {name: gpu, url: "http://192.0.2.1:8000", type: openai-compatible, auth: {type: bearer, token_file: /keys/gpu}}
clients:
  - {name: alice, key_file: /keys/alice, keychain: {gpu: {key_file: /keys/alice-gpu}}}
  - {name: bob, key: bob-secret-0123456789, keychain: {gpu: {shared: true}}}
`

func TestLive_WhatNeedsARestart(t *testing.T) {
	now, err := Parse([]byte(liveConfig), "olla.yaml")
	require.NoError(t, err)
	assert.Equal(t, []string{"/keys/alice", "/keys/alice-gpu", "/keys/gpu", "/keys/viewer"}, now.SecretFiles())

	next, err := Parse([]byte("server: {port: 40200}\nproxy: {engine: sherpa, load_balancer: priority, queue: {enabled: true}}\n"), "olla.yaml")
	require.NoError(t, err)
	names, err := now.NeedsRestart(next)
	require.NoError(t, err)
	assert.Subset(t, names, []string{"server.port", "proxy.queue.enabled", "dashboard.viewer_key_file"})
	for _, name := range names {
		assert.NotContains(t, name, "endpoints")
		assert.NotContains(t, name, "clients")
	}
	next, err = Parse([]byte(liveConfig+"model_aliases: {talk: [m]}\n"), "olla.yaml")
	require.NoError(t, err)
	next.Dashboard.Links = []DashboardLink{{Name: "logs", URL: "https://logs.invalid"}}
	names, err = now.NeedsRestart(next)
	require.NoError(t, err)
	assert.Empty(t, names, "aliases and links take effect at once")
	names, err = now.NeedsRestart(now)
	require.NoError(t, err)
	assert.Empty(t, names)

	changed, err := now.WithMembers(Members{Endpoints: now.Members().Endpoints}, nil)
	assert.Error(t, err, "the viewer key needs clients")
	assert.Nil(t, changed)
	changed, err = now.WithMembers(Members{Clients: now.Clients[1:], Endpoints: now.Members().Endpoints}, nil)
	require.NoError(t, err)
	assert.Len(t, changed.Clients, 1)
	assert.Len(t, now.Clients, 2)

	named := now.Members()
	named.Aliases = map[string][]string{"talk": {"m"}}
	named.Links = []DashboardLink{{Name: "logs", URL: "https://logs.invalid"}, {Name: "gone", URL: "https://gone.invalid", Endpoint: "gone"}}
	changed, err = now.WithMembers(named, nil)
	require.NoError(t, err)
	assert.Equal(t, named.Aliases, changed.ModelAliases)
	assert.Equal(t, named.Links[:1], changed.Dashboard.Links, "one to a host that is not there leads nowhere")
	assert.Empty(t, now.ModelAliases)
	named.Links = []DashboardLink{{Name: "logs", URL: "javascript:alert(1)"}}
	_, err = now.WithMembers(named, nil)
	assert.Error(t, err)
}

func TestParse_ErrorsHaveNoValues(t *testing.T) {
	_, err := Parse([]byte("clients:\n  - {name: a, key: x, max_concurrent: my-secret-0123456789}\n"), "olla.yaml")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "my-secret")
	assert.Contains(t, err.Error(), "line 2")
}
