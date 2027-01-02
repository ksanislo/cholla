package config

import (
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// defaultDowngradeAfter is long enough that a pause in the work on a better model does not
	// cost two loads, which take minutes each.
	defaultDowngradeAfter = 30 * time.Minute
	// defaultRecentNeed is how far back a host looks for what was needed when its better model
	// makes room. Half the usual downgrade_after, so that a task asked for now is still the one
	// that takes the model's place.
	defaultRecentNeed = 15 * time.Minute
	// defaultLoadEmptyAtPercent leaves as much room again as is in use while the model loads.
	defaultLoadEmptyAtPercent = 50
	// defaultMaxWait has to outlast a load of a model, or requests are refused shortly before
	// their turn. The balancer takes a load for failed after 15 minutes, whatever the host, and
	// coding agents commonly give up after 30. In between, so that both hold.
	defaultMaxWait = 20 * time.Minute
	// defaultAnswerTimeout is for a host that reads a very long prompt, which can take most of an
	// hour on a slow one. A host that is gone is noticed by its health checks and the connection.
	defaultAnswerTimeout = time.Hour
	// keyedMaxBodySize is room for a long chat with many pictures. It takes memory, so it is only
	// for those who have a key.
	keyedMaxBodySize = 512 << 20
)

// written says which settings somebody has chosen, in the file or the environment. A false or a 0
// cannot be told from nothing once it is in a Config.
type written map[string]any

// readWritten cannot fail: what is not valid is reported by those who read the whole of data.
func readWritten(data []byte) written {
	var w map[string]any // or the sections would be of type written too
	_ = yaml.Unmarshal(data, &w)
	return w
}

// has reports whether the setting at path, with dots, has a value. env is the variable that also
// sets it, or empty.
func (w written) has(path, env string) bool {
	if env != "" && os.Getenv(env) != "" {
		return true
	}
	var at any = map[string]any(w)
	for name := range strings.SplitSeq(path, ".") {
		section, ok := at.(map[string]any)
		if !ok {
			return false
		}
		at = section[name]
	}
	return at != nil
}

// settleDefaults adapts those defaults that depend on other settings, once all of these are read.
func (c *Config) settleDefaults(w written) {
	c.Dashboard.followsClients = !w.has("dashboard.access_policy.allowed_cidrs", "") && c.Dashboard.ViewerKeyFile == ""
	switch {
	case c.Proxy.LoadBalancer != queueLoadBalancer:
		// Somebody has chosen another way to share out requests. These belong to ours, and some
		// of them are refused without it.
		unless := func(path, env string, on *bool) {
			if !w.has(path, env) {
				*on = false
			}
		}
		unless("proxy.queue.enabled", "", &c.Proxy.Queue.Enabled)
		unless("proxy.context_fit.enabled", "", &c.Proxy.ContextFit.Enabled)
		unless("proxy.sticky_sessions.enabled", "OLLA_PROXY_STICKY_SESSIONS_ENABLED", &c.Proxy.StickySessions.Enabled)
		if !w.has("proxy.model_affinity.load_empty_at_percent", "") {
			c.Proxy.ModelAffinity.LoadEmptyAtPercent = 0
		}
	case c.ModelRankingFile != "" || len(c.QualityTiers) > 0:
		if !w.has("quality.downgrade_after", "") {
			c.Quality.DowngradeAfter = defaultDowngradeAfter
		}
		// Whoever has set only the other time wants this one as well. It cannot be longer than
		// that, and is 0 where nothing goes back.
		if !w.has("quality.recent_need", "") {
			c.Quality.RecentNeed = min(defaultRecentNeed, max(0, c.Quality.DowngradeAfter))
		}
	}
	// Without clients everybody who reaches the port gets in, so there the limits stay.
	if len(c.Clients) == 0 {
		return
	}
	for i := range c.Clients {
		if c.Clients[i].OrBetter == nil {
			c.Clients[i].OrBetter = new(c.TakesBetter())
		}
	}
	if !w.has("server.request_limits.max_body_size", "OLLA_SERVER_MAX_BODY_SIZE") {
		c.Server.RequestLimits.MaxBodySize = keyedMaxBodySize
	}
	if !w.has("server.rate_limits.global_requests_per_minute", "OLLA_SERVER_GLOBAL_RATE_LIMIT") {
		c.Server.RateLimits.GlobalRequestsPerMinute = 0
	}
	if !w.has("server.rate_limits.per_ip_requests_per_minute", "OLLA_SERVER_PER_IP_RATE_LIMIT") {
		c.Server.RateLimits.PerIPRequestsPerMinute = 0
	}
}

// RoutingInForce lists, for the log, what decides where requests go and how it is set: names and
// values in turn.
func (c *Config) RoutingInForce() []any {
	or := func(on bool, value any) any {
		if !on {
			return "off"
		}
		return value
	}
	queue, affinity := c.Proxy.Queue, c.Proxy.ModelAffinity
	return []any{
		"load_balancer", c.Proxy.LoadBalancer,
		"queue_max_wait", or(queue.Enabled, queue.MaxWait),
		"sticky_sessions", or(c.Proxy.StickySessions.Enabled, "on"),
		"context_fit", or(c.Proxy.ContextFit.Enabled, "on"),
		"load_empty_at_percent", or(affinity.LoadEmptyAtPercent > 0, affinity.LoadEmptyAtPercent),
		"downgrade_after", or(c.Quality.DowngradeAfter > 0, c.Quality.DowngradeAfter),
		"recent_need", or(c.Quality.RecentNeed > 0, c.Quality.RecentNeed),
	}
}
