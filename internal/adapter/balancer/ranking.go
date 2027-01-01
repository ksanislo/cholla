package balancer

import (
	"context"
	"maps"
	"slices"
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
	downgradeAfter time.Duration
}

// SetRanking tells the tracker how models compare. With downgradeAfter, a request may
// replace a better model than it needs once nothing has needed that one for so long. A new
// ranking starts that time again, because the needs noted before went by the old one.
func (l *LoadedModels) SetRanking(tiers map[string]int, downgradeAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ranking = ranking{tiers: tiers, tasks: l.tasks, downgradeAfter: downgradeAfter, rankedAt: time.Now()}
	for _, host := range l.hosts {
		clear(host.needs)
		host.back = goingBack{rest: host.back.rest}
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

// floorOf is the worst tier that would do for the request: a request that a worse model
// could answer as well does not need a better one, whichever it gets.
func (r *ranking) floorOf(ctx context.Context, served string) (floor int, ok bool) {
	choice := constants.GetModelChoice(ctx)
	if levels := choice.Levels(); levels != nil {
		return levels.Floor, true
	}
	if floor := domain.RequestTaskFrom(ctx).Floor; floor != nil {
		return *floor, true // the model is the other Olla's choice, and not what its client named
	}
	if choice == nil {
		return r.tierOf(served)
	}
	for _, model := range choice.Models() {
		if tier, ranked := r.tierOf(model); ranked {
			floor, ok = max(floor, tier), true
		}
	}
	return floor, ok
}

// noteNeed records which tier a request needed the model for.
func (h *hostModels) noteNeed(model string, floor int, now time.Time) {
	needs := h.needs[model]
	if needs == nil {
		needs = make(map[int]time.Time, 1)
		h.needs[model] = needs
	}
	needs[floor] = now
}

// noteLoaded starts the clock for models that have just been loaded and forgets the others.
func (h *hostModels) noteLoaded(now time.Time) {
	for model := range h.loaded {
		if _, ok := h.since[model]; !ok {
			h.since[model] = now
		}
	}
	gone := func(model string) bool {
		_, loaded := h.loaded[model]
		_, pending := h.pending[model]
		return !loaded && !pending
	}
	maps.DeleteFunc(h.since, func(model string, _ time.Time) bool { return gone(model) })
	maps.DeleteFunc(h.needs, func(model string, _ map[int]time.Time) bool { return gone(model) })
}

// lastNeeded is when a request last needed model rather than one of tier, or when it was
// loaded if none has since. ok is false when that is not known.
func (h *hostModels) lastNeeded(model string, tier int) (last time.Time, ok bool) {
	last, ok = h.since[model]
	for floor, at := range h.needs[model] {
		if floor < tier && at.After(last) {
			last = at
		}
	}
	return last, ok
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
		l.loadsAlongside(c.model) || c.endpoint.Availability.OnlyWhenLoaded() {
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
		if last, known := host.lastNeeded(model, tier); !known || now.Sub(later(last, l.rankedAt)) < l.downgradeAfter {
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
		at := last.Add(l.downgradeAfter)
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
			var needed time.Time
			for floor, at := range host.needs[model] {
				if floor <= status.Tier && at.After(needed) {
					needed = at
				}
			}
			if !needed.IsZero() {
				status.LastNeeded = &needed
			}
			last, known := host.lastNeeded(model, status.Tier+1)
			status.Downgradable = known && l.downgradeAfter > 0 && !status.InUse && now.Sub(later(last, l.rankedAt)) >= l.downgradeAfter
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
