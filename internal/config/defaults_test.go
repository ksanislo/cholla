package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// effective is cfg as the config file would have to say it.
func effective(t *testing.T, cfg *Config) map[string]any {
	t.Helper()
	text, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	values := map[string]any{}
	require.NoError(t, yaml.Unmarshal(text, &values))
	clients, _ := values["clients"].([]any)
	for _, entry := range clients {
		// 0.16.2 left out what is false.
		if client, ok := entry.(map[string]any); ok && client["or_better"] == false {
			delete(client, "or_better")
		}
	}
	return values
}

// since016 parses a config and names the settings that version 0.16.2 understood otherwise.
// Its view is in testdata, written by that version with the same code as effective.
func since016(t *testing.T, name string) (changed []string, now *Config) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".yaml"))
	require.NoError(t, err)
	now, err = Parse(data, "olla.yaml")
	require.NoError(t, err)
	before := map[string]any{}
	text, err := os.ReadFile(filepath.Join("testdata", name+".effective.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(text, &before))
	changed = differences("", before, effective(t, now))
	slices.Sort(changed)
	return changed, now
}

func TestWhatAConfigSaysKeepsItsMeaning(t *testing.T) {
	changed, _ := since016(t, "style-0.16")
	assert.Empty(t, changed, "everything that has another default now stands in this file")

	changed, now := since016(t, "short-0.16")
	assert.Equal(t, []string{
		"discovery.health_tick_interval", "discovery.model_discovery.interval",
		"proxy.connection_timeout", "proxy.context_fit.enabled", "proxy.load_balancer",
		"proxy.model_affinity.load_empty_at_percent", "proxy.queue.enabled", "proxy.queue.max_wait",
		"proxy.read_timeout", "proxy.response_header_timeout", "proxy.response_timeout",
		"proxy.sticky_sessions.enabled", "proxy.sticky_sessions.idle_ttl_seconds", "proxy.sticky_sessions.key_sources",
		"server.read_timeout", "server.root_routes", "server.shutdown_timeout",
	}, changed, "a default that changes belongs in the CHANGELOG, then here")
	assert.Equal(t, 100, now.Server.RateLimits.PerIPRequestsPerMinute, "without clients anybody can send")
}

func TestDefaultsThatDependOnOthers(t *testing.T) {
	ranking := filepath.Join(t.TempDir(), "ranking.yaml")
	require.NoError(t, os.WriteFile(ranking, []byte("ranking: [big, small]\ntasks: {chat: small}\n"), 0o600))
	const (
		client = "clients: [{name: alice, key: alice-key-0123456789}]\n"
		other  = "proxy: {load_balancer: round-robin}\n"
	)
	ranked := "model_ranking_file: " + ranking + "\n"

	type inForce struct {
		downgrade, recent, maxWait time.Duration
		body                       int64
		percent, global, perIP     int
		queue, context, sticky     bool
		better                     []bool // of each client
	}
	usual := inForce{maxWait: 20 * time.Minute, body: 100 << 20, percent: 50, global: 1000, perIP: 100, queue: true, context: true, sticky: true}
	but := func(change func(*inForce)) inForce {
		changed := usual
		change(&changed)
		return changed
	}
	keyed := func(f *inForce) { f.body, f.global, f.perIP, f.better = 512<<20, 0, 0, []bool{false} }
	off := func(f *inForce) { f.queue, f.context, f.sticky, f.percent = false, false, false, 0 }

	for name, tc := range map[string]struct {
		env  map[string]string
		text string
		want inForce
	}{
		"nothing":                     {text: "server: {port: 40114}\n", want: usual},
		"empty sections":              {text: "quality:\nproxy:\n  queue:\n  context_fit:\n    enabled:\n", want: usual},
		"settings beside them":        {text: "proxy: {queue: {retry_after: 5s}, context_fit: {bytes_per_token: 3}}\n", want: usual},
		"switched off":                {text: "proxy: {queue: {enabled: false}, context_fit: {enabled: false}, sticky_sessions: {enabled: false}, model_affinity: {load_empty_at_percent: 0}}\n", want: but(off)},
		"a ranking":                   {text: ranked, want: but(func(f *inForce) { f.downgrade, f.recent = 30*time.Minute, 15*time.Minute })},
		"quality tiers":               {text: "quality_tiers: [{name: a, models: [big]}]\n", want: but(func(f *inForce) { f.downgrade, f.recent = 30*time.Minute, 15*time.Minute })},
		"a ranking, chosen back":      {text: ranked + "quality: {recent_need: 5m}\n", want: but(func(f *inForce) { f.downgrade, f.recent = 30*time.Minute, 5*time.Minute })},
		"a ranking, never back":       {text: ranked + "quality: {downgrade_after: 0s}\n", want: usual},
		"a ranking, back after 1h":    {text: ranked + "quality: {downgrade_after: 1h}\n", want: but(func(f *inForce) { f.downgrade, f.recent = time.Hour, 15*time.Minute })},
		"a ranking, back after 5m":    {text: ranked + "quality: {downgrade_after: 5m}\n", want: but(func(f *inForce) { f.downgrade, f.recent = 5*time.Minute, 5*time.Minute })},
		"a ranking, always default":   {text: ranked + "quality: {recent_need: 0s}\n", want: but(func(f *inForce) { f.downgrade, f.recent = 30*time.Minute, 0 })},
		"another balancer":            {text: other, want: but(off)},
		"another balancer from env":   {env: map[string]string{"OLLA_PROXY_LOAD_BALANCER": "round-robin"}, want: but(off)},
		"another balancer and sticky": {text: "proxy: {load_balancer: round-robin, sticky_sessions: {enabled: true}}\n", want: but(func(f *inForce) { off(f); f.sticky = true })},
		"and sticky from env": {text: other, env: map[string]string{"OLLA_PROXY_STICKY_SESSIONS_ENABLED": "true"},
			want: but(func(f *inForce) { off(f); f.sticky = true })},
		"clients":    {text: client, want: but(keyed)},
		"no clients": {text: "clients: []\n", want: usual},
		"clients and limits": {text: client + "server: {request_limits: {max_body_size: 1000}, rate_limits: {global_requests_per_minute: 7, per_ip_requests_per_minute: 3}}\n",
			want: but(func(f *inForce) { f.body, f.global, f.perIP, f.better = 1000, 7, 3, []bool{false} })},
		"clients and limits from env": {text: client, env: map[string]string{"OLLA_SERVER_MAX_BODY_SIZE": "1KB", "OLLA_SERVER_GLOBAL_RATE_LIMIT": "7", "OLLA_SERVER_PER_IP_RATE_LIMIT": "3"},
			want: but(func(f *inForce) { f.body, f.global, f.perIP, f.better = 1024, 7, 3, []bool{false} })},
		"clients and a ranking": {text: ranked + "clients: [{name: alice, key: alice-key-0123456789}, {name: bob, key: bob-key-0123456789, or_better: false}]\n",
			want: but(func(f *inForce) {
				keyed(f)
				f.downgrade, f.recent, f.better = 30*time.Minute, 15*time.Minute, []bool{true, false}
			})},
	} {
		t.Run(name, func(t *testing.T) {
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			for way, parse := range map[string]func([]byte, string) (*Config, error){"start": Parse, "live": ParseLive} {
				cfg, err := parse([]byte(tc.text), "olla.yaml")
				require.NoError(t, err, way)
				proxy, limits := &cfg.Proxy, &cfg.Server.RateLimits
				var better []bool
				for i := range cfg.Clients {
					better = append(better, cfg.Clients[i].TakesBetter())
				}
				assert.Equal(t, tc.want, inForce{
					downgrade: cfg.Quality.DowngradeAfter, recent: cfg.Quality.RecentNeed, maxWait: proxy.Queue.MaxWait, body: cfg.Server.RequestLimits.MaxBodySize,
					percent: proxy.ModelAffinity.LoadEmptyAtPercent, global: limits.GlobalRequestsPerMinute, perIP: limits.PerIPRequestsPerMinute,
					queue: proxy.Queue.Enabled, context: proxy.ContextFit.Enabled, sticky: proxy.StickySessions.Enabled, better: better,
				}, way)
			}
		})
	}

	_, err := Parse([]byte(ranked+other), "olla.yaml")
	require.ErrorContains(t, err, "load_balancer", "another balancer was asked for, so it is not replaced")
	_, err = Parse([]byte("proxy: {load_balancer: round-robin, queue: {enabled: true}}\n"), "olla.yaml")
	require.ErrorContains(t, err, "load_balancer")
}

func TestRoutingInForceSaysWhatIsOff(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, "[load_balancer priority queue_max_wait 20m0s sticky_sessions on context_fit on load_empty_at_percent 50 downgrade_after off recent_need off]",
		fmt.Sprint(cfg.RoutingInForce()))
	cfg.Proxy.LoadBalancer = "round-robin"
	cfg.settleDefaults(nil)
	assert.Equal(t, "[load_balancer round-robin queue_max_wait off sticky_sessions off context_fit off load_empty_at_percent off downgrade_after off recent_need off]",
		fmt.Sprint(cfg.RoutingInForce()))
}
