package balancer

import (
	"context"
	"maps"
	"net/http"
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

	// nothingSuitableRetryAfter is how soon a client may ask again when no suitable model is
	// loaded and none may be.
	nothingSuitableRetryAfter = 30 * time.Second
)

// LoadedModels tracks which models endpoints hold in memory, so the priority
// balancer can avoid evicting one that is being used. The endpoints report the
// state through SetLoaded; selections add what is about to change.
type LoadedModels struct {
	// instead says since when better models have answered for one that is named, by its name.
	instead map[string]insteadFor
	// onFleet is called after a peer has reported, unless it is nil.
	onFleet func()
	hosts   map[string]*hostModels
	// alongside names models that load without evicting others.
	alongside map[string]struct{}
	ranking
	hotOverflow int64
	swapProtect time.Duration
	// loadEmptyAt is a percentage, see LoadEmptyAt.
	loadEmptyAt int
	mu          sync.Mutex
}

type hostModels struct {
	reportedAt time.Time
	// goodUntil replaces the usual age limit of a report, for a peer that answers when there
	// is something new.
	goodUntil time.Time
	// touched is when a request was last sent here, for picking the endpoint whose
	// model is least likely to be missed.
	touched time.Time
	// ended is when a request here last ended.
	ended  time.Time
	loaded map[string]struct{}
	// alongside holds loaded models that take no room from the others.
	alongside map[string]struct{}
	// starting holds those of the above that are still loading, by the endpoint's own report.
	starting map[string]struct{}
	// pending holds models a selected request will load.
	pending map[string]*pendingLoad
	// turns holds until when each model counts as in use after a pinned conversation's turn.
	turns map[string]*chatTurns
	// since holds when each loaded model was first seen, needs what requests have needed it for,
	// by the models that would have done, and others when somebody who does not go through this
	// Olla last used it.
	since  map[string]time.Time
	needs  map[string]map[string]*need
	others map[string]time.Time
	// ahead is the last load that no client waited for.
	ahead aheadLoad
	// peer is set instead of the models above when the endpoint is another Olla.
	peer peerState
	// back is about its return to the model it goes back to.
	back goingBack
}

// pendingLoad is a load that a selected request will cause. It may have come and gone
// between two reports, and then no report ever shows it.
type pendingLoad struct {
	// since is when the model was first selected. Later selections do not move it, or a busy
	// model would never be confirmed.
	since time.Time
	last  time.Time // the latest selection
	// after holds when each other model was first selected after the last selection of this one.
	after map[string]time.Time
	// overtaken is when the first report was asked for that showed a model selected after this
	// one. It is zero until then.
	overtaken time.Time
	// missed is set once a later report did not have the model either, though no request was
	// running that could have kept the load waiting.
	missed bool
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
// requested: one asked for before a selection cannot confirm that selection's load. starting
// are those of models that are still loading. They take their room already.
func (l *LoadedModels) SetLoaded(endpointURL string, models []string, asOf time.Time, starting ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	host := l.host(endpointURL)
	host.reportedAt = time.Now()
	host.loaded = make(map[string]struct{}, len(models))
	host.alongside, host.starting = nil, nil
	for _, model := range starting {
		if host.starting == nil {
			host.starting = make(map[string]struct{}, 1)
		}
		host.starting[normaliseModelName(model)] = struct{}{}
	}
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
		if load, ok := host.pending[name]; ok && !asOf.Before(load.since) {
			delete(host.pending, name)
		}
	}
	for _, load := range host.pending {
		switch {
		case !load.overtaken.IsZero():
			// With nothing loaded at all, this may be the load that is under way.
			load.missed = len(host.loaded) > 0 && (load.missed || asOf.After(load.overtaken) && !asOf.Before(host.ended))
		case load.overtakenBy(host.loaded, asOf):
			load.overtaken = asOf
		}
	}
	host.ahead.noteReport(host.reports(host.ahead.model), host.reportedAt)
	l.noteLoaded(host, host.reportedAt)
}

// overtakenBy reports whether a report asked for at asOf shows a model that was selected after
// this one.
func (p *pendingLoad) overtakenBy(loaded map[string]struct{}, asOf time.Time) bool {
	for model, asked := range p.after {
		if _, ok := loaded[model]; ok && !asOf.Before(asked) {
			return true
		}
	}
	return false
}

// noteEnd records that a request ended at an endpoint, which may let an expected load begin.
func (l *LoadedModels) noteEnd(endpointURL string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpointURL]
	if !ok {
		return
	}
	host.ended = time.Now()
	for _, load := range host.pending {
		load.missed = false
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
		host.alongside, host.starting = nil, nil
		host.peer.models = nil
		// It lost the model because it was away, not because there was little to do.
		host.ahead.worked = false
		clear(host.pending)
		clear(host.since)
		clear(host.needs)
		clear(host.others)
		host.back.guard.replaced = time.Time{} // what it loads next is no return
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
		turns := host.turnsOf(normaliseModelName(model))
		turns.unnamed = later(turns.unnamed, now.Add(l.swapProtect))
		turns.until, host.touched = later(turns.until, turns.unnamed), now
		host.noteOthers(model, now)
	}
}

func (l *LoadedModels) loadsAlongside(model string) bool {
	_, ok := l.alongside[normaliseModelName(model)]
	return ok
}

func (l *LoadedModels) host(endpointURL string) *hostModels {
	host, ok := l.hosts[endpointURL]
	if !ok {
		host = &hostModels{
			pending: make(map[string]*pendingLoad), turns: make(map[string]*chatTurns),
			since: make(map[string]time.Time), needs: make(map[string]map[string]*need), others: make(map[string]time.Time),
		}
		l.hosts[endpointURL] = host
	}
	return host
}

// expire drops state that has aged out, given the endpoint's active requests, and loads that it
// has refused.
func (h *hostModels) expire(now time.Time, active int64, said *domain.Availability) {
	// A host that has been out may have been started anew, so what it said before does not
	// count until it says it again. What a peer said is about its hosts rather than itself.
	if h.peer.models == nil && !h.reportedAt.IsZero() && said.BackSince(h.reportedAt) {
		h.reportedAt = time.Time{}
	}
	for model, load := range h.pending {
		// With nothing running there, no request can still be waiting for the load.
		age := now.Sub(load.since)
		if age > pendingLoadMax || (active == 0 && (load.missed || age > pendingLoadGrace || said.LostLoadSince(model, load.last))) || said.DeclinedLoadSince(model, load.since) {
			delete(h.pending, model)
		}
	}
	for model, turns := range h.turns {
		if !now.Before(turns.until) {
			delete(h.turns, model)
		}
	}
}

// known reports whether the endpoint's memory state can be relied on.
func (h *hostModels) known(now time.Time) bool {
	return !h.reportedAt.IsZero() && (now.Sub(h.reportedAt) <= loadedStateTTL || now.Before(h.goodUntil))
}

// models returns what the endpoint holds, or is about to. While a load is expected
// the current models are treated as gone: sending one of them another request would
// make the backend swap straight back. If something selected later has been loaded already,
// that is what it holds, whether or not the expected load is still to come.
func (h *hostModels) models() map[string]struct{} {
	if len(h.pending) == 0 {
		return h.loaded
	}
	models := make(map[string]struct{}, len(h.pending)+len(h.loaded))
	coming := false
	for model, load := range h.pending {
		models[model] = struct{}{}
		coming = coming || load.overtaken.IsZero()
	}
	if !coming {
		maps.Copy(models, h.loaded)
	}
	return models
}

// reports is whether the endpoint itself has said that it has model loaded, and not only that it
// is loading it.
func (h *hostModels) reports(model string) bool {
	name := normaliseModelName(model)
	if _, starting := h.starting[name]; starting {
		return false
	}
	_, loaded := h.loaded[name]
	_, alongside := h.alongside[name]
	return loaded || alongside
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
	recent   time.Time // until when recent chats need what it holds, zero if none do
	endpoint *domain.Endpoint
	model    string // the one to ask for
	replaces []string
	fill     fill // unlike active and limit, also right for a peer
	// loadTime is how long the endpoint takes to load model, 0 if unknown.
	loadTime time.Duration
	// idle is for how long nobody has used it, in whole minutes: less makes no difference.
	idle     time.Duration
	cost     int // compares the loaded models that could answer, lower is better
	active   int64
	limit    int64 // 0 = no limit
	kept     int64 // places under the limit that are not for this request
	hot      bool  // holds a model that can answer the request
	reported bool  // hot by the endpoint's own report, not only because a load is expected
	holds    bool  // the same, but also said of a peer that has no place for it
	occupied bool  // known to hold only other models
	inUse    bool  // what it holds would be missed
	busy     bool  // what it holds is running requests right now
	blocked  bool  // must not be chosen, but what it holds still matters
	heldBack bool  // blocked only because its turn to join has not come
	ahead    bool  // loading the model without a client that waits for it
	// unfit has no model that can answer loaded, and must not load one.
	unfit bool
	// downgrade replaces a better model than the request needs.
	downgrade bool
	// lastOfTask holds the only loaded model that a task of the ranking could use.
	lastOfTask bool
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
	steps := []func() []*domain.Endpoint{
		func() []*domain.Endpoint {
			return cheapest(candidates, func(c *swapCandidate) bool { return c.hot && c.under(0) })
		},
		func() []*domain.Endpoint { return emptyWithSlot(candidates) },
		func() []*domain.Endpoint {
			return cheapest(candidates, func(c *swapCandidate) bool { return !lowRank && c.hot && c.under(hotOverflow) })
		},
		func() []*domain.Endpoint { return idleWithSlot(candidates) },
		func() []*domain.Endpoint {
			return cheapest(candidates, func(c *swapCandidate) bool { return !lowRank && c.hot })
		},
	}
	for _, step := range steps {
		if picked := step(); len(picked) > 0 {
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

// cheapest returns the endpoints that match and, of those with a loaded model that can
// answer, hold the best suited one.
func cheapest(candidates []swapCandidate, matches func(*swapCandidate) bool) []*domain.Endpoint {
	var picked []*domain.Endpoint
	var cost int
	for i := range candidates {
		c := &candidates[i]
		if !matches(c) {
			continue
		}
		if len(picked) == 0 || c.cost < cost {
			picked, cost = picked[:0], c.cost
		}
		if c.cost == cost {
			picked = append(picked, c.endpoint)
		}
	}
	return picked
}

// preferred narrows picked to the first host on the task's list that has a suitable model
// loaded and a free place. Without one it changes nothing: a preference is no reason to
// wait, to load a model or to go over a limit.
func preferred(ctx context.Context, candidates []swapCandidate, picked []*domain.Endpoint) []*domain.Endpoint {
	for _, host := range domain.RequestTaskFrom(ctx).PreferHosts {
		for i := range candidates {
			c := &candidates[i]
			if strings.EqualFold(c.endpoint.Name, host) && c.hot && c.under(0) && slices.Contains(picked, c.endpoint) {
				return []*domain.Endpoint{c.endpoint}
			}
		}
	}
	return picked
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
// ago, because their models are the least likely to be missed. Those used within the same
// minute are told apart by what they would lose, if they say so.
func leastRecentWithSlot(candidates []swapCandidate) []*domain.Endpoint {
	candidates = sparingTasks(candidates)
	var longest []*domain.Endpoint
	var idle time.Duration
	for i := range candidates {
		c := &candidates[i]
		if !c.under(0) {
			continue
		}
		if len(longest) == 0 || c.idle > idle {
			longest, idle = longest[:0], c.idle
		}
		if c.idle == idle {
			longest = append(longest, c.endpoint)
		}
	}
	longest = fewestLost(longest)

	var picked []*domain.Endpoint
	var oldest time.Time
	for i := range candidates {
		c := &candidates[i]
		switch {
		case !slices.Contains(longest, c.endpoint):
		case len(picked) == 0 || c.touched.Before(oldest):
			picked, oldest = append(picked[:0:0], c.endpoint), c.touched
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
func (p *PrioritySelector) selectAvoidingSwaps(ctx context.Context, routable []*domain.Endpoint) (*domain.Endpoint, error) {
	l := p.loadedModels
	if !p.weighsModels(ctx, routable) {
		return nil, nil //nolint:nilnil // nil means that plain capacity routing decides
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	candidates := make([]swapCandidate, 0, len(routable))
	for _, endpoint := range routable {
		candidate := p.swapCandidate(ctx, l, endpoint, now)
		if candidate.unfit {
			continue
		}
		p.considerDowngrade(ctx, &candidate, now)
		candidates = append(candidates, candidate)
	}
	holdBack(candidates)
	l.markLastOfTask(candidates, nil, now)
	if len(candidates) == 0 {
		return nil, errNothingSuitable()
	}

	picked := rankSwapCandidates(candidates, l.hotOverflow, isLowRank(ctx))
	if constants.GetModelChoice(ctx).Levels() != nil {
		picked = sparingRunning(candidates, picked)
	}
	// Without a ticket of its own the request has no counted prompt, and the hosts are then
	// told apart by what a usual prompt of theirs cost.
	prompt := int64(0)
	if ticket := domain.TicketOf(ctx); ticket != nil {
		prompt = ticket.PromptTokens
	}
	// Nothing here knows where the conversation of this request is kept, so no host is told
	// that it has read any of the prompt.
	picked = p.pickSoonest(ctx, candidates, preferred(ctx, candidates, picked), prompt, "", false)
	chosen := p.selectByPriority(picked, chosenModel(candidates), candidateFill(candidates))
	p.loadAhead(ctx, candidates, chosen, now)
	p.commit(ctx, candidates, chosen, now)
	return chosen, nil
}

// errNothingSuitable is for a request that accepts better models only where they are
// loaded, when none is and no endpoint may load the one it names.
func errNothingSuitable() error {
	return &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: nothingSuitableRetryAfter,
		Code: domain.RefusedNotLoaded, Reason: "no endpoint has a suitable model loaded, and none may load one for this request",
	}
}

// sparingRunning keeps a choice that has to replace a model in use away from models that
// are running requests, if it can.
func sparingRunning(candidates []swapCandidate, picked []*domain.Endpoint) []*domain.Endpoint {
	var idle []swapCandidate
	for i := range candidates {
		c := &candidates[i]
		chosen := slices.Contains(picked, c.endpoint)
		if chosen && (!c.occupied || !c.busy) {
			return picked
		}
		if c.occupied && !c.busy {
			idle = append(idle, *c)
		}
	}
	if spared := leastRecentWithSlot(idle); len(spared) > 0 {
		return spared
	}
	return picked
}

// commit records the choice. The caller holds the lock.
func (p *PrioritySelector) commit(ctx context.Context, candidates []swapCandidate, chosen *domain.Endpoint, now time.Time) {
	for i := range candidates {
		if c := &candidates[i]; c.endpoint == chosen {
			p.logLoad(c)
			p.loadedModels.noteReplaced(c, now)
			p.loadedModels.record(ctx, chosen, c.model, now)
			return
		}
	}
}

// weighsModels reports whether what endpoints have loaded matters to this request.
func (p *PrioritySelector) weighsModels(ctx context.Context, endpoints []*domain.Endpoint) bool {
	if p.loadedModels != nil && constants.GetModelChoice(ctx).Levels() != nil {
		return true
	}
	return p.loadedModels != nil && requestedModel(ctx, endpoints[0]) != "" &&
		slices.ContainsFunc(endpoints, (*domain.Endpoint).ReportsLoaded)
}

// swapCandidate describes endpoint to the ranking. The caller holds l's lock.
func (p *PrioritySelector) swapCandidate(ctx context.Context, l *LoadedModels, endpoint *domain.Endpoint, now time.Time) swapCandidate {
	candidate := swapCandidate{
		endpoint: endpoint,
		active:   p.activeRequests(endpoint),
	}
	if lacks(ctx, endpoint) {
		candidate.unfit = true
		return candidate
	}
	p.setLimit(ctx, &candidate, requestedModel(ctx, endpoint))
	candidate.busy = candidate.active > 0 || endpoint.Availability.Queued() > 0
	host := l.host(endpoint.URLString)
	candidate.touched = later(host.touched, endpoint.Availability.IdleSince())
	candidate.idle = now.Sub(candidate.touched).Truncate(time.Minute)
	host.expire(now, candidate.active, endpoint.Availability)
	if !host.known(now) {
		candidate.model, _, _ = pickModel(ctx, endpoint, nil)
		candidate.unfit = unfit(ctx, candidate.model)
		p.setLimit(ctx, &candidate, candidate.model)
		return candidate
	}
	if endpoint.Peer {
		candidate = host.peer.candidate(candidate, constants.GetModelChoice(ctx), modelCandidates(ctx, endpoint), l.hotOverflow, isLowRank(ctx))
		candidate.reported = candidate.hot
		host.noteAhead(&candidate, now)
		return candidate
	}

	models := host.models()
	candidate.model, candidate.hot, candidate.cost = pickModel(ctx, endpoint, host.answerable())
	candidate.holds = candidate.hot
	candidate.reported = candidate.hot && host.reports(candidate.model)
	candidate.loadTime = endpoint.Availability.LoadTime(candidate.model)
	candidate.unfit = unfit(ctx, candidate.model)
	p.setLimit(ctx, &candidate, candidate.model)
	candidate.occupied = !candidate.hot && len(models) > 0 && !l.loadsAlongside(candidate.model)
	candidate.replaces = slices.Sorted(maps.Keys(models))
	candidate.inUse = candidate.busy
	for model := range models {
		turns, ok := host.turns[model]
		if !ok {
			continue
		}
		until := turns.until
		if !candidate.hot {
			// What the chat had here cannot answer it any more, so it is of no use to it.
			until = turns.byOthers(ctx)
		}
		if now.Before(until) {
			candidate.inUse, candidate.recent = true, later(candidate.recent, until)
		}
	}
	host.noteAhead(&candidate, now)
	p.makeRoom(ctx, &candidate, host, now)
	return candidate
}

// setLimit applies the places that the endpoint has with model loaded.
func (p *PrioritySelector) setLimit(ctx context.Context, c *swapCandidate, model string) {
	c.limit = p.activeLimit(c.endpoint, model)
	c.kept = p.kept(ctx, c.endpoint, c.limit)
	c.fill = newFill(c.active, c.limit, c.kept)
}

// chosenModel is what each of candidates would be asked for.
func chosenModel(candidates []swapCandidate) func(*domain.Endpoint) string {
	return func(endpoint *domain.Endpoint) string {
		for i := range candidates {
			if candidates[i].endpoint == endpoint {
				return candidates[i].model
			}
		}
		return ""
	}
}

// unfit reports whether pickModel found nothing that the request may use.
func unfit(ctx context.Context, model string) bool {
	return model == "" && constants.GetModelChoice(ctx).Levels() != nil
}

// record notes that a request for name is on its way to endpoint. The caller holds the lock.
func (l *LoadedModels) record(ctx context.Context, endpoint *domain.Endpoint, name string, now time.Time) {
	host := l.host(endpoint.URLString)
	delete(l.instead, normaliseModelName(name))
	if endpoint.Peer {
		l.recordPeer(ctx, endpoint, host, now)
		return
	}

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
		if protect := l.protectFor(ctx); protect > 0 {
			host.turnsOf(model).note(ctx, now.Add(protect), now)
		}
		for other, turns := range host.turns {
			if other != model {
				turns.drop(ctx)
			}
		}
	}
	l.noteRun(ctx, host, model, enoughOn(ctx, endpoint), now)
	for other, load := range host.pending {
		if other == model {
			clear(load.after)
		} else if _, ok := load.after[model]; !ok {
			load.after[model] = now
		}
	}
	load, expected := host.pending[model]
	if _, held := host.models()[model]; !held || expected && !load.overtaken.IsZero() {
		if constants.GetModelChoice(ctx).Levels() != nil {
			// This load ends any other that is still expected. Were both to count as
			// loaded, the next request would pick the nearer one and swap it back in.
			clear(host.pending)
		}
		host.pending[model] = &pendingLoad{since: now, after: make(map[string]time.Time)}
	}
	if load, ok := host.pending[model]; ok {
		load.last = now
	}
}

// protectFor is how long a model is kept after a turn of the request's conversation.
func (l *LoadedModels) protectFor(ctx context.Context) time.Duration {
	if levels := constants.GetModelChoice(ctx).Levels(); levels != nil && levels.SwapProtect != nil {
		return *levels.SwapProtect
	}
	if client := domain.ClientFrom(ctx); client != nil && client.SwapProtect != nil {
		return *client.SwapProtect
	}
	return l.swapProtect
}

// recordPeer picks the model a peer is asked for and counts the request against the
// slots it reported. What the peer does to its hosts shows in its next report.
func (l *LoadedModels) recordPeer(ctx context.Context, endpoint *domain.Endpoint, host *hostModels, now time.Time) {
	if choice := constants.GetModelChoice(ctx); choice != nil && host.known(now) {
		if candidates := choice.Candidates(endpoint.URLString); len(candidates) > 0 {
			if offer := host.peer.pick(choice, candidates, isLowRank(ctx)); offer.model != "" {
				choice.Pick(endpoint.URLString, offer.model)
			}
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
	host := l.host(endpoint.URLString)
	host.expire(now, active, endpoint.Availability)
	var held map[string]struct{}
	if host.known(now) {
		held = host.answerable()
	}
	model, _, _ := pickModel(ctx, endpoint, held)
	l.record(ctx, endpoint, model, now)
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

// pickModel returns the model endpoint should answer the request with, and whether it is
// among those held. Without levels that is the most preferred one held, else the most
// preferred. The model is empty if the request must not load any it could ask for.
func pickModel(ctx context.Context, endpoint *domain.Endpoint, held map[string]struct{}) (model string, hot bool, cost int) {
	if lacks(ctx, endpoint) {
		return "", false, 0
	}
	loaded := func(name string) bool {
		_, ok := held[normaliseModelName(name)]
		return ok
	}
	if choice := constants.GetModelChoice(ctx); choice != nil && len(choice.Candidates(endpoint.URLString)) > 0 {
		return choice.PickAmong(endpoint.URLString, loaded, endpoint.Availability.MayLoad)
	}
	model = requestedModel(ctx, endpoint)
	return model, loaded(model), 0
}

// stillLoaded reports whether endpoint has a model for the request in memory, by what it has
// reported after then. known is false until it has.
func (p *PrioritySelector) stillLoaded(ctx context.Context, endpoint *domain.Endpoint, then time.Time) (loaded, known bool) {
	if p.loadedModels == nil || endpoint.Peer || !endpoint.ReportsLoaded() {
		return true, true
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	host := l.host(endpoint.URLString)
	if !host.reportedAt.After(then) {
		return false, false
	}
	_, loaded, _ = pickModel(ctx, endpoint, host.answerable())
	return loaded, true
}

// modelCandidates returns the models that may answer the request on endpoint, most
// preferred first. There is always at least one, except for an endpoint that lacks them.
func modelCandidates(ctx context.Context, endpoint *domain.Endpoint) []string {
	if lacks(ctx, endpoint) {
		return nil
	}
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
