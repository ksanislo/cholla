package balancer

import (
	"context"
	"maps"
	"slices"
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
	hosts map[string]*hostModels
	// alongside names models that load without evicting others.
	alongside   map[string]struct{}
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
	// alongside holds loaded models that take no room from the others.
	alongside map[string]struct{}
	// pending holds models a selected request will load, by when it was selected.
	pending map[string]time.Time
	// turns holds when a pinned conversation last used each model here.
	turns map[string]time.Time
	// peer is set instead of the models above when the endpoint is another Olla.
	peer peerState
}

// NewLoadedModels creates a tracker. hotOverflow is how many requests above its
// limit an endpoint may take before another one is made to swap; swapProtect is how
// long after a conversation's turn its model still counts as in use. alongside names
// models the backends keep next to the others, so they neither evict nor get evicted.
func NewLoadedModels(hotOverflow int, swapProtect time.Duration, alongside ...string) *LoadedModels {
	names := make(map[string]struct{}, len(alongside))
	for _, model := range alongside {
		names[normaliseModelName(model)] = struct{}{}
	}
	return &LoadedModels{
		alongside:   names,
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
	host.alongside = nil
	for _, model := range models {
		name := normaliseModelName(model)
		if l.loadsAlongside(name) {
			if host.alongside == nil {
				host.alongside = make(map[string]struct{}, 1)
			}
			host.alongside[name] = struct{}{}
			continue
		}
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
		host.alongside = nil
		host.peer.models = nil
		clear(host.pending)
	}
}

// NoteUse counts models as in use for as long as after a pinned conversation's turn.
func (l *LoadedModels) NoteUse(endpointURL string, models []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	host, now := l.host(endpointURL), time.Now()
	for _, model := range models {
		if l.loadsAlongside(model) {
			continue
		}
		host.turns[normaliseModelName(model)], host.touched = now, now
	}
}

func (l *LoadedModels) loadsAlongside(model string) bool {
	_, ok := l.alongside[normaliseModelName(model)]
	return ok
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

// answerable returns every model that can answer without a load: models plus those
// kept alongside them, which a swap does not touch.
func (h *hostModels) answerable() map[string]struct{} {
	if len(h.alongside) == 0 {
		return h.models()
	}
	all := maps.Clone(h.alongside)
	maps.Copy(all, h.models())
	return all
}

// swapCandidate is one endpoint as the ranking sees it.
type swapCandidate struct {
	touched  time.Time
	endpoint *domain.Endpoint
	active   int64
	limit    int64 // 0 = no limit
	kept     int64 // places under the limit that are not for this request
	hot      bool  // holds a model that can answer the request
	occupied bool  // known to hold only other models
	inUse    bool  // what it holds would be missed
	busy     bool  // what it holds is running requests right now
	blocked  bool  // must not be chosen, but what it holds still matters
}

func (c *swapCandidate) under(extra int64) bool {
	return !c.blocked && (c.limit <= 0 || c.active+c.kept < c.limit+extra)
}

// rankSwapCandidates returns the endpoints a request should choose between, by
// priority. Each step costs more than the one before it: a free slot on a loaded
// model, a load that evicts nothing, sharing a loaded model a little beyond its
// limit, evicting an idle model, sharing without bound, and only when the model is
// loaded nowhere, evicting one in use where there is still a free slot.
//
// Low-rank requests get no overflow allowance. Once no free slot is left that spares the
// models in use, they go over the limit on the lowest-priority endpoint they can share
// without evicting anything, which keeps the preferred endpoints clear.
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

	if lowRank {
		if shared := sharedWithoutEviction(candidates); len(shared) > 0 {
			return lowestPriority(shared)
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

// sharedWithoutEviction returns the endpoints that hold the model, plus those not known
// to hold another one, provided the model is held somewhere at all.
func sharedWithoutEviction(candidates []swapCandidate) []*domain.Endpoint {
	var shared []*domain.Endpoint
	held := false
	for i := range candidates {
		held = held || candidates[i].hot
		if !candidates[i].occupied {
			shared = append(shared, candidates[i].endpoint)
		}
	}
	if !held {
		return nil
	}
	return shared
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
// is not loaded settles on one endpoint rather than loading it on several. When several
// models can answer, the endpoint and its model are chosen together.
func (p *PrioritySelector) selectAvoidingSwaps(ctx context.Context, routable []*domain.Endpoint) *domain.Endpoint {
	l := p.loadedModels
	if !p.weighsModels(ctx, routable) {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	candidates := make([]swapCandidate, 0, len(routable))
	for _, endpoint := range routable {
		candidates = append(candidates, p.swapCandidate(ctx, l, endpoint, now))
	}

	chosen := p.selectByPriority(rankSwapCandidates(candidates, l.hotOverflow, isLowRank(ctx)))
	l.record(ctx, chosen, now)
	return chosen
}

// weighsModels reports whether what endpoints have loaded matters to this request.
func (p *PrioritySelector) weighsModels(ctx context.Context, endpoints []*domain.Endpoint) bool {
	return p.loadedModels != nil && requestedModel(ctx, endpoints[0]) != "" &&
		slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.LoadedModelsURLString != "" })
}

// swapCandidate describes endpoint to the ranking. The caller holds l's lock.
func (p *PrioritySelector) swapCandidate(ctx context.Context, l *LoadedModels, endpoint *domain.Endpoint, now time.Time) swapCandidate {
	candidate := swapCandidate{
		endpoint: endpoint,
		active:   p.activeRequests(endpoint),
		limit:    p.activeLimit(endpoint),
		kept:     p.kept(ctx, endpoint),
	}
	candidate.busy = candidate.active > 0
	host := l.host(endpoint.URLString)
	candidate.touched = host.touched
	host.expire(now, candidate.active, l.swapProtect)
	if !host.known(now) {
		return candidate
	}
	if endpoint.Peer {
		return host.peer.candidate(candidate, modelCandidates(ctx, endpoint), l.hotOverflow, isLowRank(ctx))
	}

	models := host.models()
	var model string
	model, candidate.hot = pickModel(ctx, endpoint, host.answerable())
	candidate.occupied = !candidate.hot && len(models) > 0 && !l.loadsAlongside(model)
	candidate.inUse = candidate.active > 0
	for model := range models {
		if _, ok := host.turns[model]; ok {
			candidate.inUse = true
		}
	}
	return candidate
}

// record notes that a request is on its way to endpoint. The caller holds the lock.
func (l *LoadedModels) record(ctx context.Context, endpoint *domain.Endpoint, now time.Time) {
	host := l.host(endpoint.URLString)
	if endpoint.Peer {
		l.recordPeer(ctx, endpoint, host, now)
		return
	}

	var held map[string]struct{}
	if host.known(now) {
		held = host.answerable()
	}
	name, _ := pickModel(ctx, endpoint, held)
	if choice := constants.GetModelChoice(ctx); choice != nil && name != "" {
		choice.Pick(endpoint.URLString, name)
	}
	model := normaliseModelName(name)
	if l.loadsAlongside(model) {
		// Says nothing about whether the models that can be evicted would be missed.
		return
	}
	host.touched = now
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

// recordPeer picks the model a peer is asked for and counts the request against the
// slots it reported. What the peer does to its hosts shows in its next report.
func (l *LoadedModels) recordPeer(ctx context.Context, endpoint *domain.Endpoint, host *hostModels, now time.Time) {
	if choice := constants.GetModelChoice(ctx); choice != nil && host.known(now) {
		if candidates := choice.Candidates(endpoint.URLString); len(candidates) > 0 {
			name, _, _ := host.peer.pick(candidates, isLowRank(ctx))
			choice.Pick(endpoint.URLString, name)
		}
	}
	host.touched = now
	host.peer.sent = append(host.peer.sent, now)
}

// ObservePinned records a request the sticky wrapper sent without asking Select, so
// the models that pinned conversations rely on count as in use. The pin decides the
// endpoint only; which of the request's models answers is still chosen here.
func (p *PrioritySelector) ObservePinned(ctx context.Context, endpoint *domain.Endpoint) {
	if p.loadedModels == nil {
		return
	}
	active := p.activeRequests(endpoint)

	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.host(endpoint.URLString).expire(now, active, l.swapProtect)
	l.record(ctx, endpoint, now)
}

// requestedModel is the name the endpoint will be asked for, which an alias may make
// different on each one.
func requestedModel(ctx context.Context, endpoint *domain.Endpoint) string {
	if model, ok := constants.GetEndpointModel(ctx, endpoint.URLString); ok {
		return model
	}
	model, _ := constants.GetModel(ctx)
	return model
}

// pickModel returns the model endpoint should answer the request with, and whether it
// is among those held: the most preferred one held, else the most preferred.
func pickModel(ctx context.Context, endpoint *domain.Endpoint, held map[string]struct{}) (model string, hot bool) {
	candidates := modelCandidates(ctx, endpoint)
	for _, candidate := range candidates {
		if _, ok := held[normaliseModelName(candidate)]; ok {
			return candidate, true
		}
	}
	return candidates[0], false
}

// modelCandidates returns the models that may answer the request on endpoint, most
// preferred first. There is always at least one.
func modelCandidates(ctx context.Context, endpoint *domain.Endpoint) []string {
	if choice := constants.GetModelChoice(ctx); choice != nil {
		if candidates := choice.Candidates(endpoint.URLString); len(candidates) > 0 {
			return candidates
		}
	}
	return []string{requestedModel(ctx, endpoint)}
}

// normaliseModelName folds case because request names are lowercased before routing.
func normaliseModelName(model string) string {
	return strings.ToLower(model)
}
