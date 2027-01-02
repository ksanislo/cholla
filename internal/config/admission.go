package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// queueLoadBalancer is the only balancer that knows which endpoints have a free place.
const queueLoadBalancer = "priority"

// saguaroFormat is both the endpoint type and the loaded_models_format of a Saguaro.
const saguaroFormat = "saguaro"

// UsesRank reports whether a request's rank decides anything in Olla. Rank routing is one
// such thing; the order of the queue and places kept free are the others.
func (c *Config) UsesRank() bool {
	return c.Proxy.RankRouting.Enabled || c.Proxy.Queue.Enabled || c.ReservesSlots()
}

// The names under which a Saguaro reads a request's rank.
const (
	saguaroRankHeader = constants.HeaderXSaguaroRank
	saguaroRankField  = "rank"
)

// SendsRank reports whether an endpoint is told the rank of requests in Olla's own words: a
// Saguaro, or another Olla, which may have one.
func (c *Config) SendsRank() bool {
	return slices.ContainsFunc(c.Discovery.Static.Endpoints, func(ep EndpointConfig) bool {
		return ep.Peer || strings.EqualFold(ep.Type, saguaroFormat) || strings.EqualFold(ep.LoadedModelsFormat, saguaroFormat)
	})
}

// RankSources says where a request's rank is read from. With a Saguaro or a peer that
// includes the names that those read, even if the config does not mention them. A client
// could otherwise claim there what its max_rank does not allow.
func (c *Config) RankSources() RankRoutingConfig {
	sources := c.Proxy.RankRouting
	if sources.RankHeader == "" && c.SendsRank() &&
		!slices.ContainsFunc(sources.Headers, func(name string) bool { return strings.EqualFold(name, saguaroRankHeader) }) {
		sources.RankHeader = saguaroRankHeader
	}
	if sources.RankField == "" && strings.EqualFold(sources.RankHeader, saguaroRankHeader) && !strings.EqualFold(sources.BodyField, saguaroRankField) {
		sources.RankField = saguaroRankField
	}
	return sources
}

// RankHeaders lists every header that may tell a backend a rank: those the config names and
// those that backends are known to read.
func (c *Config) RankHeaders() []string {
	sources := c.RankSources()
	return distinct(slices.Concat([]string{sources.RankHeader}, sources.Headers, constants.RankHeaders))
}

// RankFields is RankHeaders for the fields of a body. Without a body_field the config says
// that a "priority" means something else, so only the field for numbers counts, if any. A
// Saguaro or a peer reads them whatever the config here says.
func (c *Config) RankFields() []string {
	sources := c.RankSources()
	if sources.BodyField == "" && !c.SendsRank() {
		return distinct([]string{sources.RankField})
	}
	return distinct(append([]string{sources.RankField, sources.BodyField}, constants.RankFields...))
}

// distinct drops empty names and those that differ from an earlier one only in case.
func distinct(names []string) []string {
	var kept []string
	for _, name := range names {
		if name != "" && !containsFold(kept, name) {
			kept = append(kept, name)
		}
	}
	return kept
}

// FixesRank reports whether an endpoint has a header of its own that tells it a rank.
func (c *Config) FixesRank() bool {
	if !slices.ContainsFunc(c.Discovery.Static.Endpoints, func(ep EndpointConfig) bool { return len(ep.Headers) > 0 }) {
		return false
	}
	names := c.RankHeaders()
	return slices.ContainsFunc(c.Discovery.Static.Endpoints, func(ep EndpointConfig) bool {
		for own := range ep.Headers {
			if slices.ContainsFunc(names, func(name string) bool { return constants.SameHeader(own, name) }) {
				return true
			}
		}
		return false
	})
}

// ReservesSlots reports whether an endpoint keeps places for more important requests.
func (c *Config) ReservesSlots() bool {
	return slices.ContainsFunc(c.Discovery.Static.Endpoints, func(ep EndpointConfig) bool { return ep.ReservedSlots > 0 })
}

// LimitsClients reports whether a client has a limit on its running requests.
func (c *Config) LimitsClients() bool {
	return slices.ContainsFunc(c.Clients, func(client ClientConfig) bool {
		if client.MaxConcurrent > 0 {
			return true
		}
		for _, entry := range client.Keychain {
			if entry.MaxConcurrent > 0 {
				return true
			}
		}
		return false
	})
}

func (c *Config) validateAdmission() error {
	if err := c.Proxy.RankRouting.validate(c.UsesRank()); err != nil {
		return err
	}
	if err := c.Proxy.Queue.validate(); err != nil {
		return err
	}
	if c.Proxy.ContextFit.Enabled && c.Proxy.ContextFit.BytesPerToken < 1 {
		return fmt.Errorf("proxy.context_fit.bytes_per_token must be at least 1, got %v", c.Proxy.ContextFit.BytesPerToken)
	}
	if (c.Proxy.Queue.Enabled || c.ReservesSlots()) && c.Proxy.LoadBalancer != queueLoadBalancer {
		return fmt.Errorf("proxy.queue and reserved_slots need proxy.load_balancer %q, got %q", queueLoadBalancer, c.Proxy.LoadBalancer)
	}
	for i := range c.Discovery.Static.Endpoints {
		ep := &c.Discovery.Static.Endpoints[i]
		if ep.ContextSize < 0 {
			return fmt.Errorf("endpoint %q: context_size must be >= 0, got %d", ep.Name, ep.ContextSize)
		}
		if ep.JoinAtPercent < 0 || ep.JoinAtPercent > 100 {
			return fmt.Errorf("endpoint %q: join_at_percent must be 1 to 100, or 0 for off, got %d", ep.Name, ep.JoinAtPercent)
		}
		if ep.JoinAtPercent > 0 && c.Proxy.LoadBalancer != queueLoadBalancer {
			return fmt.Errorf("endpoint %q: join_at_percent needs proxy.load_balancer %q, got %q", ep.Name, queueLoadBalancer, c.Proxy.LoadBalancer)
		}
		if err := ep.validateLoadClass(); err != nil {
			return err
		}
		if ep.LoadClass != "" && c.Proxy.LoadBalancer != queueLoadBalancer {
			return fmt.Errorf("endpoint %q: load_class needs proxy.load_balancer %q, got %q", ep.Name, queueLoadBalancer, c.Proxy.LoadBalancer)
		}
		if ep.ReservedSlots < 0 {
			return fmt.Errorf("endpoint %q: reserved_slots must be >= 0, got %d", ep.Name, ep.ReservedSlots)
		}
		limit := ep.MaxActive
		if limit == 0 {
			limit = c.Proxy.PriorityBusyThreshold
		}
		// Keeping every place would shut the others out for good, and quietly. Where the
		// host says how many it has, that is seen to while running.
		if ep.ReservedSlots > 0 && ep.ReservedSlots >= limit && (limit > 0 || !ep.reportsSlots()) {
			return fmt.Errorf("endpoint %q: reserved_slots (%d) must be less than its max_active (%d)", ep.Name, ep.ReservedSlots, limit)
		}
	}
	return nil
}

// validateLoadClass says whether the endpoint's class is one of the five, and whether it is
// left to the two numbers it stands in for.
func (e *EndpointConfig) validateLoadClass() error {
	if e.LoadClass == "" {
		return nil
	}
	if _, ok := domain.ParseLoadClass(e.LoadClass); !ok {
		return fmt.Errorf("endpoint %q: load_class must be one of all-first, front-loaded, normal, rear-loaded, all-last, got %q", e.Name, e.LoadClass)
	}
	if e.Priority != nil || e.JoinAtPercent > 0 {
		return fmt.Errorf("endpoint %q: load_class cannot be set with priority or join_at_percent", e.Name)
	}
	return nil
}

// reportsSlots says whether the endpoint tells how many requests it can run at once.
func (e *EndpointConfig) reportsSlots() bool {
	return e.ModelSlots || e.SlotsURL != "" || e.LoadedModelsFormat == saguaroFormat ||
		(e.Type == saguaroFormat && !e.Peer && e.LoadedModelsURL == "")
}

func (q *QueueConfig) validate() error {
	if !q.Enabled {
		return nil
	}
	if q.MaxWait <= 0 {
		return fmt.Errorf("proxy.queue.max_wait must be > 0, got %v", q.MaxWait)
	}
	if q.RetryAfter < 0 || q.AgeStep < 0 || q.MaxQueued < 0 || q.MaxQueuedPerClient < 0 {
		return errors.New("proxy.queue.retry_after, age_step, max_queued and max_queued_per_client must be >= 0")
	}
	if q.MaxQueuedBytes <= 0 {
		return fmt.Errorf("proxy.queue.max_queued_bytes must be > 0, got %d", q.MaxQueuedBytes)
	}
	return nil
}
