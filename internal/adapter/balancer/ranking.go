package balancer

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// ranking is the tier of each ranked model, and when a model may make room for a worse one.
type ranking struct {
	rankedAt time.Time      // needs from before then went by other tiers
	tiers    map[string]int // by config.QualityModelKey, 0 for the best
	// tasks holds the models that may answer each task, by config.QualityModelKey.
	tasks          []map[string]struct{}
	worst          int // the last of these
	downgradeAfter time.Duration
	// recentNeed is how far back a host looks for what requests needed when its better model
	// has to make room. 0 goes to the default model alone.
	recentNeed time.Duration
	// recent holds the models that requests needed lately, by config.QualityModelKey.
	recent map[string]recently
}

// recently is a model that requests needed, and when the last of them did.
type recently struct {
	name string
	at   time.Time
}

// maxRecent bounds the number of models remembered as needed lately. There are about as many as
// the ranking has models that requests ask for.
const maxRecent = 64

// SetRanking tells the tracker how models compare. With downgradeAfter, a request may
// replace a better model than it needs once nothing has needed that one for so long, and with
// recentNeed the model a host goes to is the best of those that requests needed within that time
// rather than the default one alone. A new ranking starts the needs of each host again, because
// those went by the old ranking; what requests needed lately is kept, since a model is still the
// model whatever the new file says of the others.
func (l *LoadedModels) SetRanking(tiers map[string]int, downgradeAfter, recentNeed time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ranking = ranking{tiers: tiers, tasks: l.tasks, downgradeAfter: downgradeAfter, recentNeed: recentNeed, rankedAt: time.Now(), recent: l.recent}
	for _, tier := range tiers {
		l.worst = max(l.worst, tier)
	}
	for _, host := range l.hosts {
		clear(host.needs)
		host.back = goingBack{rest: host.back.rest, guard: host.back.guard}
	}
}

// SetTasks tells the tracker which models may answer each task, so that the last host with
// one of them is the last to load something else.
func (l *LoadedModels) SetTasks(tasks [][]string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tasks = make([]map[string]struct{}, 0, len(tasks))
	for _, models := range tasks {
		keys := make(map[string]struct{}, len(models))
		for _, model := range models {
			keys[config.QualityModelKey(model)] = struct{}{}
		}
		l.tasks = append(l.tasks, keys)
	}
}

func (r *ranking) tierOf(model string) (tier int, ok bool) {
	tier, ok = r.tiers[config.QualityModelKey(model)]
	return tier, ok
}

// need is that requests which the same models would do for have used one of them.
type need struct {
	// enough holds these models, by config.QualityModelKey.
	enough map[string]struct{}
	// at is when the last one came or ended, and running how many have not ended.
	at      time.Time
	running int
	// floor is the worst tier among them, or -1 if none has one.
	floor int
}

// maxNeeds is how many such sets are told apart for one model. There are about as many as the
// ranking has tasks, unless every request lists other models.
const maxNeeds = 64

// enoughOn returns the models that would do for the request on endpoint. That is what is left of
// its choice there once pictures, tools, the context and the length of the chat have been looked
// at, so whatever is not among them could not have answered. A better one is needed then, and only
// then.
func enoughOn(ctx context.Context, endpoint *domain.Endpoint) []string {
	if enough := domain.RequestTaskFrom(ctx).Enough; enough != nil {
		return enough.Candidates(endpoint.URLString) // the model is the other Olla's choice, and not what its client named
	}
	if choice := constants.GetModelChoice(ctx); choice != nil {
		if models := choice.Enough(endpoint.URLString); len(models) > 0 {
			return models
		}
	}
	return []string{requestedModel(ctx, endpoint)}
}

// wouldDo reports whether model is one of enough.
func wouldDo(enough []string, model string) bool {
	return slices.ContainsFunc(enough, func(m string) bool { return config.QualityModelKey(m) == config.QualityModelKey(model) })
}

// noteRecent remembers what the request needed, which is the least capable of the models that would
// do for it: a better one was needed only because that one could not answer. The caller holds the
// lock.
func (l *LoadedModels) noteRecent(enough []string, now time.Time) {
	needed, tier := "", -1
	for _, name := range enough {
		if rank, ranked := l.tierOf(name); ranked && rank > tier {
			needed, tier = name, rank
		}
	}
	if needed == "" {
		return // nothing here has a tier, so no host goes anywhere on account of it
	}
	if l.recent == nil {
		l.recent = make(map[string]recently, maxRecent)
	}
	l.recent[config.QualityModelKey(needed)] = recently{name: needed, at: now}
	// Only when there is too much of it: this is the request path, and bestRecent passes over
	// what has gone by all the same.
	if len(l.recent) >= maxRecent {
		l.pruneRecent(now)
	}
}

// pruneRecent drops what has gone by, and the oldest if there is still too much of it. The caller
// holds the lock.
func (l *LoadedModels) pruneRecent(now time.Time) {
	maps.DeleteFunc(l.recent, func(_ string, r recently) bool { return now.Sub(r.at) > l.recentNeed })
	for len(l.recent) >= maxRecent {
		oldest, at := "", time.Time{}
		for key, r := range l.recent {
			if oldest == "" || r.at.Before(at) {
				oldest, at = key, r.at
			}
		}
		if oldest == "" {
			return
		}
		delete(l.recent, oldest)
	}
}

// noteNeed records that a request has used model, or wants to, which enough would do for.
func (l *LoadedModels) noteNeed(h *hostModels, model string, enough []string, now time.Time) *need {
	if l.recentNeed > 0 {
		l.noteRecent(enough, now)
	}
	set := make(map[string]struct{}, len(enough))
	floor := -1
	for _, name := range enough {
		set[config.QualityModelKey(name)] = struct{}{}
		if tier, ranked := l.tierOf(name); ranked {
			floor = max(floor, tier)
		}
	}
	needs := h.needs[model]
	if needs == nil {
		needs = make(map[string]*need, 1)
		h.needs[model] = needs
	}
	key := strings.Join(slices.Sorted(maps.Keys(set)), "\n")
	known := needs[key]
	if known == nil && len(needs) >= maxNeeds {
		maps.DeleteFunc(needs, func(_ string, n *need) bool { return n.running == 0 && now.Sub(n.at) > l.waitOf(h) })
		if len(needs) >= maxNeeds {
			// As if nothing else would have done, which at worst keeps the model for longer.
			key, set, floor = "", nil, 0
			known = needs[key]
		}
	}
	if known == nil {
		known = &need{enough: set, floor: floor}
		needs[key] = known
	}
	known.at = now
	return known
}

// noteRun is noteNeed for a request that now goes to the host. It counts until it ends, since an
// answer may take longer than what the model is kept for.
func (l *LoadedModels) noteRun(ctx context.Context, h *hostModels, model string, enough []string, now time.Time) {
	noted := l.noteNeed(h, model, enough, now)
	if l.downgradeAfter <= 0 {
		return
	}
	noted.running++
	context.AfterFunc(ctx, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		noted.running--
		noted.at = time.Now()
	})
}

// noteLoaded starts the clock for models that have just been loaded and forgets the others.
func (l *LoadedModels) noteLoaded(h *hostModels, now time.Time) {
	for model := range h.loaded {
		if _, ok := h.since[model]; !ok {
			h.since[model] = now
			l.noteReturn(h, model, now)
			delete(l.instead, model)
		}
	}
	gone := func(model string) bool {
		_, loaded := h.loaded[model]
		_, pending := h.pending[model]
		return !loaded && !pending
	}
	maps.DeleteFunc(h.since, func(model string, _ time.Time) bool { return gone(model) })
	maps.DeleteFunc(h.needs, func(model string, _ map[string]*need) bool { return gone(model) })
	maps.DeleteFunc(h.others, func(model string, _ time.Time) bool { return gone(model) })
}

// endTolerance is how far apart a host and this Olla may be about when a request has ended: the
// host counts in whole seconds, and the answer is on its way for a moment.
const endTolerance = 2 * time.Second

// WatchesOthers reports whether the endpoint has a model that is kept for as long as it is used.
func (l *LoadedModels) WatchesOthers(endpointURL string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpointURL]
	if !ok || l.downgradeAfter <= 0 {
		return false
	}
	for model := range host.loaded {
		if tier, ranked := l.tierOf(model); ranked && tier < l.worst {
			return true
		}
	}
	return false
}

// NoteOthers records that somebody who does not go through this Olla used model at that time, or
// whatever the endpoint has loaded if model is empty. Another one is gone already.
func (l *LoadedModels) NoteOthers(endpointURL, model string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpointURL]
	if !ok {
		return
	}
	if _, loaded := host.loaded[normaliseModelName(model)]; model != "" && !loaded {
		return
	}
	for name := range host.loaded {
		host.noteOthers(name, at)
	}
}

// NoteIdle does the same where the endpoint only says since when nobody has used it. If that is
// later than the last request of ours, it was somebody else.
func (l *LoadedModels) NoteIdle(endpointURL string, since time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpointURL]
	if !ok || since.Before(host.ended.Add(endTolerance)) || since.Before(host.touched.Add(endTolerance)) {
		return
	}
	for name := range host.loaded {
		host.noteOthers(name, since)
	}
}

func (h *hostModels) noteOthers(model string, at time.Time) {
	model = normaliseModelName(model)
	h.others[model] = later(h.others[model], at)
}

// lastNeeded is when something last needed model where lesser would not have done, or when it was
// loaded if nothing has since. What others do with it counts, since nobody knows what would have
// done for them. ok is false when it is not known.
func (h *hostModels) lastNeeded(model, lesser string, now time.Time) (last time.Time, ok bool) {
	last, ok = h.since[model]
	last = later(last, h.others[model])
	return later(last, h.lastUsed(model, now, func(n *need) bool {
		_, would := n.enough[config.QualityModelKey(lesser)]
		return !would
	})), ok
}

// lastUsed is when the last of those requests for model came or ended that count, or zero.
func (h *hostModels) lastUsed(model string, now time.Time, counts func(*need) bool) (last time.Time) {
	for _, n := range h.needs[model] {
		switch {
		case !counts(n):
		case n.running > 0:
			return now
		default:
			last = later(last, n.at)
		}
	}
	return last
}

func later(x, y time.Time) time.Time {
	if x.After(y) {
		return x
	}
	return y
}

// considerDowngrade turns an endpoint with a better model than the request needs into one
// that is free to load the model it asks for, if nothing has needed the better one for long
// enough and nobody is using it. The caller holds the lock.
func (p *PrioritySelector) considerDowngrade(ctx context.Context, c *swapCandidate, now time.Time) {
	l := p.loadedModels
	choice := constants.GetModelChoice(ctx)
	levels := choice.Levels()
	if l.downgradeAfter <= 0 || levels == nil || !c.hot || c.inUse || c.endpoint.Peer ||
		l.loadsAlongside(c.model) || c.endpoint.Availability.NeedsLoaded() {
		return
	}
	if choice.IsKept(c.model) {
		return // a conversation keeps its model
	}
	host := l.host(c.endpoint.URLString)
	wanted, _, _ := choice.PickAmong(c.endpoint.URLString, func(string) bool { return false }, c.endpoint.Availability.MayLoad)
	if wanted == "" || len(host.pending) > 0 || levels.Level[wanted] >= levels.Level[c.model] {
		return
	}
	tier, ok := l.tierOf(wanted)
	if current, ranked := l.tierOf(c.model); !ok || !ranked || current >= tier {
		return
	}
	for model := range host.loaded {
		if last, known := host.lastNeeded(model, wanted, now); !known || now.Sub(later(last, l.rankedAt)) < l.waitOf(host) {
			return
		}
	}
	c.model, c.hot, c.cost, c.occupied, c.downgrade = wanted, false, 0, true, true
	p.setLimit(ctx, c, wanted)
}

// mayStay reports whether a conversation should go on where it is. There is no reason to once
// the model is gone from there, and with it what it remembered of the conversation: another
// endpoint may have the model, or a place that nobody else uses. A request for one certain
// model stays, except where that would interrupt everybody else for as long as a load takes.
//
// A task that prefers some hosts is one that must be quick, so it does not wait for its own.
func (p *PrioritySelector) mayStay(ctx context.Context, endpoint *domain.Endpoint) bool {
	if lacks(ctx, endpoint) {
		return false
	}
	quick := len(domain.RequestTaskFrom(ctx).PreferHosts) > 0
	oneModel := constants.GetModelChoice(ctx).Levels() == nil && !endpoint.Availability.ListsInstalled()
	// It may be here only because a better model has answered it, which is no reason to end
	// what others are running on that.
	guest := orBetter(ctx) != nil
	if p.loadedModels == nil || oneModel && !quick && !guest {
		return true
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	c := p.swapCandidate(ctx, l, endpoint, now)
	if quick && !c.under(0) {
		return false
	}
	if oneModel {
		return !guest || c.hot || !c.busy || !l.host(endpoint.URLString).known(now)
	}
	if c.unfit || endpoint.Peer || !l.host(endpoint.URLString).known(now) {
		return !c.unfit
	}
	return c.hot
}

// ModelStatus describes one loaded model.
type ModelStatus struct {
	LoadedSince *time.Time
	// LastNeeded is when a request last needed the model's own tier, not one below it.
	LastNeeded *time.Time
	Model      string
	// GoesBackAt is when GoesBackTo takes its place unless something needs it by then. It is nil
	// if nothing does.
	GoesBackAt *time.Time
	GoesBackTo string
	Tier       int // only if Ranked
	Ranked     bool
	InUse      bool
	// Downgradable is whether a request that needs less may replace it now.
	Downgradable bool
}

// ModelsOn returns what an endpoint has loaded, or nil if it does not report that.
func (p *PrioritySelector) ModelsOn(endpoint *domain.Endpoint) []ModelStatus {
	l := p.loadedModels
	if l == nil || endpoint.Peer {
		return nil
	}
	active := p.activeRequests(endpoint)
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpoint.URLString]
	now := time.Now()
	if !ok {
		return nil
	}
	host.expire(now, active, endpoint.Availability)
	if !host.known(now) {
		return nil
	}
	var goesBackAt *time.Time
	if last, goes := l.goesBack(host, endpoint, now); goes && endpoint.Availability.Paused() == "" {
		at := last.Add(l.waitOf(host))
		goesBackAt = &at
	}
	models := make([]ModelStatus, 0, len(host.loaded))
	for _, model := range slices.Sorted(maps.Keys(host.loaded)) {
		status := ModelStatus{Model: model, GoesBackAt: goesBackAt}
		if goesBackAt != nil {
			status.GoesBackTo = host.back.name
		}
		if since, known := host.since[model]; known {
			status.LoadedSince = &since
		}
		_, turn := host.turns[model]
		status.InUse = active > 0 || turn
		if status.Tier, status.Ranked = l.tierOf(model); status.Ranked {
			needed := host.lastUsed(model, now, func(n *need) bool { return n.floor <= status.Tier })
			needed = later(needed, host.others[model])
			if !needed.IsZero() {
				status.LastNeeded = &needed
			}
			since, known := host.since[model]
			status.Downgradable = known && l.downgradeAfter > 0 && !status.InUse && now.Sub(later(later(since, needed), l.rankedAt)) >= l.waitOf(host)
		}
		models = append(models, status)
	}
	return models
}

// logLoad says why an endpoint is about to replace what it has loaded.
func (p *PrioritySelector) logLoad(c *swapCandidate) {
	if p.logger == nil || !c.occupied || len(c.replaces) == 0 {
		return
	}
	reason := "every other choice was full and nothing else has the model loaded"
	switch {
	case c.downgrade:
		reason = "nothing has needed the better model for long enough"
	case !c.inUse:
		reason = "nobody has used the loaded model recently"
	}
	p.logger.Info("Endpoint will replace its loaded model",
		"endpoint", c.endpoint.Name, "model", c.model, "replaces", c.replaces, "reason", reason)
}
