package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdmissionConfig(t *testing.T) {
	const endpoint = "discovery:\n  static:\n    endpoints:\n      - url: http://localhost:8080\n        name: one\n        max_active: 2\n        "
	cfg, err := loadRetryYAML(t, "server:\n  port: 40114\n")
	require.NoError(t, err)
	assert.Equal(t, QueueConfig{
		Enabled: true, MaxWait: 20 * time.Minute, RetryAfter: time.Minute, AgeStep: time.Minute, MaxQueued: 200, MaxQueuedPerClient: 50, MaxQueuedBytes: 256 << 20,
	}, cfg.Proxy.Queue)
	assert.True(t, cfg.Proxy.ContextFit.Enabled && cfg.UsesRank())
	assert.False(t, cfg.LimitsClients())

	cfg, err = loadRetryYAML(t, "proxy:\n  load_balancer: priority\n  context_fit:\n    enabled: true\n  queue:\n    enabled: true\n    max_wait: 1m\n"+
		endpoint+"reserved_slots: 1\n        join_at_percent: 50\n        return_to_priority: false\n        context_size: 32768\n        model_slots: true\n        loaded_models_url: /running\n"+
		"clients:\n  - name: agent\n    key: agent-key-0123456789\n    max_concurrent: 4\n    keychain:\n      one: {shared: true, max_concurrent: 1}\n")
	require.NoError(t, err)
	assert.Empty(t, cfg.UnknownKeys)
	assert.Equal(t, time.Minute, cfg.Proxy.Queue.MaxWait)
	assert.True(t, cfg.UsesRank() && cfg.ReservesSlots() && cfg.LimitsClients())
	assert.Equal(t, 1, cfg.Clients[0].Keychain["one"].MaxConcurrent)
	assert.Equal(t, 50, cfg.Discovery.Static.Endpoints[0].JoinAtPercent)
	assert.False(t, *cfg.Discovery.Static.Endpoints[0].ReturnToPriority)
	assert.EqualValues(t, 32768, cfg.Discovery.Static.Endpoints[0].ContextSize)

	const priority = "proxy:\n  load_balancer: priority\n"
	for yaml, want := range map[string]string{
		"proxy:\n  load_balancer: round-robin\n  queue:\n    enabled: true\n":           "load_balancer",
		"proxy:\n  load_balancer: round-robin\n" + endpoint + "reserved_slots: 1\n":     "load_balancer",
		priority + "  queue:\n    enabled: true\n    max_wait: 0s\n":                    "max_wait",
		priority + "  queue:\n    enabled: true\n    age_step: -1s\n":                   "age_step",
		priority + "  queue:\n    enabled: true\n    max_queued_bytes: 0\n":             "max_queued_bytes",
		priority + "  context_fit:\n    enabled: true\n    bytes_per_token: 0.5\n":      "bytes_per_token",
		priority + endpoint + "reserved_slots: 2\n":                                     "max_active",
		priority + endpoint + "reserved_slots: -1\n":                                    "reserved_slots",
		priority + endpoint + "join_at_percent: 101\n":                                  "join_at_percent",
		priority + endpoint + "join_at_percent: -1\n":                                   "join_at_percent",
		"proxy:\n  load_balancer: round-robin\n" + endpoint + "join_at_percent: 5\n":    "load_balancer",
		priority + endpoint + "context_size: -1\n":                                      "context_size",
		priority + endpoint + "load_class: first\n":                                     "load_class",
		priority + endpoint + "load_class: rear-loaded\n        priority: 60\n":         "one",
		priority + endpoint + "load_class: rear-loaded\n        join_at_percent: 50\n":  "one",
		"proxy:\n  load_balancer: round-robin\n" + endpoint + "load_class: all-first\n": "load_balancer",
	} {
		_, err = loadRetryYAML(t, yaml)
		require.ErrorContains(t, err, want, yaml)
	}
}

// TestLoadClassSetting says that the word of an endpoint reaches the config as it is, and
// that one that says nothing is left to the priority and join_at_percent as before.
func TestLoadClassSetting(t *testing.T) {
	cfg, err := loadRetryYAML(t, "proxy:\n  load_balancer: priority\n  queue:\n    enabled: true\n"+
		"discovery:\n  static:\n    endpoints:\n"+
		"      - url: http://localhost:8080\n        name: one\n        load_class: front-loaded\n"+
		"      - url: http://localhost:8081\n        name: two\n        load_class: normal\n"+
		"      - url: http://localhost:8082\n        name: three\n        priority: 60\n        join_at_percent: 50\n")
	require.NoError(t, err)
	assert.Empty(t, cfg.UnknownKeys)
	endpoints := cfg.Discovery.Static.Endpoints
	assert.Equal(t, "front-loaded", endpoints[0].LoadClass)
	assert.Equal(t, "normal", endpoints[1].LoadClass)
	assert.Empty(t, endpoints[2].LoadClass)
	assert.Equal(t, 60, *endpoints[2].Priority)
	assert.Equal(t, 50, endpoints[2].JoinAtPercent)
}
