package balancer

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// loadedStateTTL is how long the last successful report counts. It rides out a
	// slow poll or two without routing on state that is no longer true.
	loadedStateTTL = 10 * time.Second

	// pendingLoadGrace is how long an expected load is believed on an idle endpoint
	// before the endpoint's own report wins again.
	pendingLoadGrace = 30 * time.Second

	// pendingLoadMax bounds an expected load on a busy endpoint, where the swap may
	// be queued behind long generations.
	pendingLoadMax = 15 * time.Minute
)

// LoadedModels tracks which models endpoints hold in memory, so the priority
// balancer can avoid evicting one that is being used. The endpoints report the
// state through SetLoaded; selections add what is about to change.
type LoadedModels struct {
	hosts       map[string]*hostModels
	hotOverflow int64
	swapProtect time.Duration
	mu          sync.Mutex
}

type hostModels struct {
	reportedAt time.Time
	// touched is when a request was last sent here, for picking the endpoint whose
	// model is least likely to be missed.
	touched time.Time
	loaded  map[string]struct{}
	// pending holds models a selected request will load, by when it was selected.
	pending map[string]time.Time
	// turns holds when a pinned conversation last used each model here.
	turns map[string]time.Time
}

// NewLoadedModels creates a tracker. hotOverflow is how many requests above its
// limit an endpoint may take before another one is made to swap; swapProtect is how
// long after a conversation's turn its model still counts as in use.
func NewLoadedModels(hotOverflow int, swapProtect time.Duration) *LoadedModels {
	return &LoadedModels{
		hosts:       make(map[string]*hostModels),
		hotOverflow: int64(hotOverflow),
		swapProtect: swapProtect,
	}
}

// SetLoaded records the models an endpoint reported. asOf is when the report was
// requested: one asked for before a selection cannot confirm that selection's load.
func (l *LoadedModels) SetLoaded(endpointURL string, models []string, asOf time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	host := l.host(endpointURL)
	host.reportedAt = time.Now()
	host.loaded = make(map[string]struct{}, len(models))
	for _, model := range models {
		name := normaliseModelName(model)
		host.loaded[name] = struct{}{}
		if selected, ok := host.pending[name]; ok && !asOf.Before(selected) {
			delete(host.pending, name)
		}
	}
}

// Forget drops everything known about an endpoint's memory, because a backend that
// went away usually comes back with nothing loaded.
func (l *LoadedModels) Forget(endpointURL string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if host, ok := l.hosts[endpointURL]; ok {
		host.reportedAt = time.Time{}
		host.loaded = nil
		clear(host.pending)
	}
}

func (l *LoadedModels) host(endpointURL string) *hostModels {
	host, ok := l.hosts[endpointURL]
	if !ok {
		host = &hostModels{pending: make(map[string]time.Time), turns: make(map[string]time.Time)}
		l.hosts[endpointURL] = host
	}
	return host
}

// expire drops state that has aged out, given the endpoint's active requests.
func (h *hostModels) expire(now time.Time, active int64, swapProtect time.Duration) {
	for model, since := range h.pending {
		age := now.Sub(since)
		if age > pendingLoadMax || (age > pendingLoadGrace && active == 0) {
			delete(h.pending, model)
		}
	}
	for model, last := range h.turns {
		if now.Sub(last) >= swapProtect {
			delete(h.turns, model)
		}
	}
}

// known reports whether the endpoint's memory state can be relied on.
func (h *hostModels) known(now time.Time) bool {
	return !h.reportedAt.IsZero() && now.Sub(h.reportedAt) <= loadedStateTTL
}

// models returns what the endpoint holds, or is about to. While a load is expected
// the current models are treated as gone: sending one of them another request would
// make the backend swap straight back.
func (h *hostModels) models() map[string]struct{} {
	if len(h.pending) == 0 {
		return h.loaded
	}
	models := make(map[string]struct{}, len(h.pending))
	for model := range h.pending {
		models[model] = struct{}{}
	}
	return models
}

// swapCandidate is one endpoint as the ranking sees it.
type swapCandidate struct {
	touched  time.Time
	endpoint *domain.Endpoint
	active   int64
	limit    int64 // 0 = no limit
	hot      bool  // holds the requested model
	occupied bool  // known to hold only other models
	inUse    bool  // what it holds would be missed
}

func (c *swapCandidate) under(extra int64) bool {
	return c.limit <= 0 || c.active < c.limit+extra
}

// rankSwapCandidates returns the endpoints a request should choose between, by
// priority. Each step costs more than the one before it: a free slot on a loaded
// model, a load that evicts nothing, sharing a loaded model a little beyond its
// limit, evicting an idle model, sharing without bound, and only when the model is
// loaded nowhere, evicting one in use where there is still a free slot.
//
// Low-rank requests never go over a limit while any endpoint has a free slot, even if
// that evicts a model in use. With no slot left they go to the lowest-priority endpoint.
func rankSwapCandidates(candidates []swapCandidate, hotOverflow int64, lowRank bool) []*domain.Endpoint {
	steps := []func(*swapCandidate) bool{
		func(c *swapCandidate) bool { return c.hot && c.under(0) },
		func(c *swapCandidate) bool { return !c.hot && !c.occupied && c.under(0) },
		func(c *swapCandidate) bool { return !lowRank && c.hot && c.under(hotOverflow) },
		func(c *swapCandidate) bool { return c.occupied && !c.inUse && c.under(0) },
		func(c *swapCandidate) bool { return !lowRank && c.hot },
	}
	for _, matches := range steps {
		var picked []*domain.Endpoint
		for i := range candidates {
			if matches(&candidates[i]) {
				picked = append(picked, candidates[i].endpoint)
			}
		}
		if len(picked) > 0 {
			return picked
		}
	}

	if picked := leastRecentWithSlot(candidates); len(picked) > 0 {
		return picked
	}

	all := make([]*domain.Endpoint, 0, len(candidates))
	for i := range candidates {
		all = append(all, candidates[i].endpoint)
	}
	if lowRank {
		return lowestPriority(all)
	}
	return all
}

// leastRecentWithSlot returns the endpoints below their limit that were used longest
// ago, because their models are the least likely to be missed.
func leastRecentWithSlot(candidates []swapCandidate) []*domain.Endpoint {
	var picked []*domain.Endpoint
	var oldest time.Time
	for i := range candidates {
		c := &candidates[i]
		switch {
		case !c.under(0):
		case len(picked) == 0 || c.touched.Before(oldest):
			picked, oldest = append(picked[:0], c.endpoint), c.touched
		case c.touched.Equal(oldest):
			picked = append(picked, c.endpoint)
		}
	}
	return picked
}

// selectAvoidingSwaps picks an endpoint by loaded model, or returns nil when none of
// them report their models and plain capacity routing should decide.
//
// The choice and its effect are recorded under one lock, so a burst for a model that
// is not loaded settles on one endpoint rather than loading it on several.
func (p *PrioritySelector) selectAvoidingSwaps(ctx context.Context, routable []*domain.Endpoint) *domain.Endpoint {
	l := p.loadedModels
	if l == nil {
		return nil
	}
	tracked := false
	for _, endpoint := range routable {
		tracked = tracked || endpoint.LoadedModelsURLString != ""
	}
	if !tracked || requestedModel(ctx, routable[0]) == "" {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	candidates := make([]swapCandidate, 0, len(routable))
	for _, endpoint := range routable {
		candidate := swapCandidate{
			endpoint: endpoint,
			active:   p.statsCollector.GetConnectionCount(endpoint.URLString),
			limit:    p.activeLimit(endpoint),
		}
		host := l.host(endpoint.URLString)
		candidate.touched = host.touched
		host.expire(now, candidate.active, l.swapProtect)
		if host.known(now) {
			models := host.models()
			_, candidate.hot = models[requestedModel(ctx, endpoint)]
			candidate.occupied = !candidate.hot && len(models) > 0
			candidate.inUse = candidate.active > 0
			for model := range models {
				if _, ok := host.turns[model]; ok {
					candidate.inUse = true
				}
			}
		}
		candidates = append(candidates, candidate)
	}

	chosen := p.selectByPriority(rankSwapCandidates(candidates, l.hotOverflow, isLowRank(ctx)))
	l.record(ctx, chosen, now)
	return chosen
}

// record notes that a request is on its way to endpoint. The caller holds the lock.
func (l *LoadedModels) record(ctx context.Context, endpoint *domain.Endpoint, now time.Time) {
	host := l.host(endpoint.URLString)
	host.touched = now
	model := requestedModel(ctx, endpoint)
	if model == "" || endpoint.LoadedModelsURLString == "" {
		return
	}
	if constants.GetStickyKey(ctx) != "" {
		host.turns[model] = now
	}
	if _, ok := host.models()[model]; !ok {
		host.pending[model] = now
	}
}

// ObservePinned records a request the sticky wrapper sent without asking Select, so
// the models that pinned conversations rely on count as in use.
func (p *PrioritySelector) ObservePinned(ctx context.Context, endpoint *domain.Endpoint) {
	if p.loadedModels == nil {
		return
	}
	p.loadedModels.mu.Lock()
	defer p.loadedModels.mu.Unlock()
	p.loadedModels.record(ctx, endpoint, time.Now())
}

// requestedModel is the name the endpoint will be asked for, which an alias may make
// different on each one.
func requestedModel(ctx context.Context, endpoint *domain.Endpoint) string {
	if aliases, ok := constants.GetModelAliasMap(ctx); ok {
		if model, ok := aliases[endpoint.URLString]; ok {
			return normaliseModelName(model)
		}
	}
	model, _ := constants.GetModel(ctx)
	return normaliseModelName(model)
}

// normaliseModelName folds case because request names are lowercased before routing.
func normaliseModelName(model string) string {
	return strings.ToLower(model)
}
