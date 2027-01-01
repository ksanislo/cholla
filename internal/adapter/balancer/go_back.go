package balancer

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// goingBack is about an endpoint that has a better model than the default one. Once nothing has
// needed that for downgradeAfter, the default model takes its place, also if nobody asks.
type goingBack struct {
	// rest is until when the endpoint is left alone, since the last try has failed.
	rest time.Time
	// model is the default one there, name as the endpoint spells it, or "" if it cannot have it.
	model, name string
	tier        int
	// leaving is set from when the turn of the endpoint has come, which was at left. It had the
	// models of had then.
	leaving bool
	left    time.Time
	had     map[string]struct{}
}

// GoingBackState is how far the endpoint is whose turn it is.
type GoingBackState int

const (
	// GoingBackNone means that no endpoint is to change its model.
	GoingBackNone GoingBackState = iota
	// GoingBackWaiting means that requests still run on the better model.
	GoingBackWaiting
	// GoingBackReady means that a request for the default model may be sent there now.
	GoingBackReady
	// GoingBackLoading means that such a request is there.
	GoingBackLoading
)

// GoingBack is the endpoint that is to load the default model in place of a better one.
type GoingBack struct {
	LastNeeded time.Time
	Endpoint   *domain.Endpoint
	Model      string
	State      GoingBackState
}

// GoBack looks for an endpoint whose better model nothing has needed for long enough. ctx is that
// of a request for the default model, which may go to endpoints. From then on requests that need
// no more than the default model do not go to the better one there. Only one endpoint at a time
// has its turn, so that not all of them load at once.
func (p *PrioritySelector) GoBack(ctx context.Context, endpoints []*domain.Endpoint) GoingBack {
	l := p.loadedModels
	if l == nil {
		return GoingBack{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.setTargets(ctx, endpoints)

	var next GoingBack
	for _, endpoint := range endpoints {
		host := l.host(endpoint.URLString)
		if endpoint.Peer || host.back.model == "" {
			continue
		}
		active := p.activeRequests(endpoint)
		host.expire(now, active, endpoint.Availability)
		if _, coming := host.pending[host.back.model]; host.back.leaving && coming {
			return GoingBack{Endpoint: endpoint, Model: host.back.name, State: GoingBackLoading}
		}
		last, ok := l.goesBack(host, endpoint, now)
		if !ok || now.Sub(last) < l.downgradeAfter || endpoint.Availability.Paused() != "" {
			host.back.leaving = false
			continue
		}
		state := GoingBackReady
		if active > 0 || endpoint.Availability.Queued() > 0 {
			state = GoingBackWaiting
		}
		found := GoingBack{Endpoint: endpoint, Model: host.back.name, State: state, LastNeeded: last}
		if host.back.leaving {
			return found
		}
		if next.Endpoint == nil || last.Before(next.LastNeeded) {
			next = found
		}
	}
	if next.Endpoint != nil {
		host := l.host(next.Endpoint.URLString)
		host.back.leaving, host.back.left, host.back.had = true, now, host.loaded
		if p.logger != nil {
			p.logger.Info("Endpoint will go back to the default model: for long enough no request has needed the better one",
				"endpoint", next.Endpoint.Name, "model", next.Model, "replaces", slices.Sorted(maps.Keys(host.loaded)),
				"last_needed", next.LastNeeded.Format(time.RFC3339), "after", l.downgradeAfter.String())
		}
	}
	return next
}

// IsNeeded reports whether something has asked for the better model of an endpoint whose turn had
// come. Once the load has begun it is too late for that, unless the endpoint has gone on to answer
// somebody else with the better one, or has loaded another for them: two that want different
// models there would otherwise have it load in turns.
func (p *PrioritySelector) IsNeeded(endpoint *domain.Endpoint) bool {
	l := p.loadedModels
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host, now := l.host(endpoint.URLString), time.Now()
	if _, done := host.loaded[host.back.model]; done || host.back.model == "" || !host.known(now) {
		return false
	}
	_, coming := host.pending[host.back.model]
	for model := range host.loaded {
		if _, had := host.back.had[model]; !had || host.others[model].After(host.back.left) {
			return true
		}
		if coming {
			continue
		}
		tier, ranked := l.tierOf(plainName(endpoint, model))
		if last, known := host.lastNeeded(model, host.back.model, now); ranked && known && tier < host.back.tier && now.Sub(last) < l.downgradeAfter {
			return true
		}
	}
	return false
}

// GoBackFailed leaves endpoint alone for a while.
func (p *PrioritySelector) GoBackFailed(endpoint *domain.Endpoint) {
	if l := p.loadedModels; l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		back := &l.host(endpoint.URLString).back
		back.rest, back.leaving = time.Now().Add(domain.FailedLoadPause), false
	}
}

// setTargets works out the default model of each endpoint. The caller holds the lock.
func (l *LoadedModels) setTargets(ctx context.Context, endpoints []*domain.Endpoint) {
	choice := constants.GetModelChoice(ctx)
	targets := make(map[string]string, len(endpoints))
	for _, endpoint := range endpoints {
		if choice.Levels() == nil || l.downgradeAfter <= 0 || endpoint.Peer || endpoint.Availability.OnlyWhenLoaded() {
			continue
		}
		model, _, _ := choice.PickAmong(endpoint.URLString, func(string) bool { return false }, endpoint.Availability.MayLoad)
		if model != "" && !l.loadsAlongside(model) {
			targets[endpoint.URLString] = model
		}
	}
	for url, host := range l.hosts {
		tier, ranked := l.tierOf(targets[url])
		if !ranked {
			host.back.model, host.back.name, host.back.leaving = "", "", false
			continue
		}
		host.back.model, host.back.name, host.back.tier = normaliseModelName(targets[url]), targets[url], tier
	}
}

// goesBack returns when a request last needed more than the default model of an endpoint that has
// only better ones loaded, or when those were loaded. ok is false for all others. The caller holds
// the lock.
func (l *LoadedModels) goesBack(host *hostModels, endpoint *domain.Endpoint, now time.Time) (last time.Time, ok bool) {
	back := &host.back
	if back.model == "" || l.downgradeAfter <= 0 || len(host.loaded) == 0 || len(host.starting) > 0 || len(host.pending) > 0 ||
		!host.known(now) || now.Before(back.rest) || endpoint.Availability.DeclinedLoadSince(back.model, now.Add(-domain.FailedLoadPause)) {
		return last, false
	}
	for model := range host.loaded {
		tier, ranked := l.tierOf(plainName(endpoint, model))
		needed, known := host.lastNeeded(model, back.model, now)
		if !ranked || !known || tier >= back.tier {
			return last, false
		}
		last = later(last, needed)
	}
	return later(last, l.rankedAt), true
}

// plainName is what the endpoint calls the model that name is another name for. The endpoint
// lists both as loaded, but the ranking may only have this one.
func plainName(endpoint *domain.Endpoint, name string) string {
	return endpoint.Availability.ModelNames().Of(name)
}

// leaves reports whether the endpoint is to get no more requests that the default model would do
// for. A call for the better one in the meantime ends that at once. The caller holds the lock.
func (l *LoadedModels) leaves(host *hostModels, endpoint *domain.Endpoint, now time.Time) bool {
	if !host.back.leaving {
		return false
	}
	last, ok := l.goesBack(host, endpoint, now)
	return ok && now.Sub(last) >= l.downgradeAfter
}

// makeRoom has c load what it asks for, once the better model there has stopped, if it needs no
// better one than the default model. The caller holds the lock.
func (p *PrioritySelector) makeRoom(ctx context.Context, c *swapCandidate, host *hostModels, now time.Time) {
	l := p.loadedModels
	if !l.leaves(host, c.endpoint, now) {
		return
	}
	c.inUse = c.busy // a chat that was here a moment ago goes on with another model
	choice := constants.GetModelChoice(ctx)
	levels := choice.Levels()
	if !c.hot || levels == nil || l.loadsAlongside(c.model) || !wouldDo(enoughOn(ctx, c.endpoint), host.back.model) {
		return
	}
	wanted, _, _ := choice.PickAmong(c.endpoint.URLString, func(string) bool { return false }, c.endpoint.Availability.MayLoad)
	if wanted == "" || levels.Level[wanted] >= levels.Level[c.model] {
		c.blocked = true // it can only have the better one, so it waits for what comes after that
		return
	}
	c.model, c.hot, c.holds, c.reported, c.cost = wanted, false, false, false, 0
	c.occupied, c.downgrade = true, true
	p.setLimit(ctx, c, wanted)
}

// noteAsked counts a request from when it asks for a place, where an endpoint is about to go back:
// what it wants would be gone when its turn comes.
func (p *PrioritySelector) noteAsked(ctx context.Context, endpoints []*domain.Endpoint) {
	l := p.loadedModels
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for _, endpoint := range endpoints {
		host, ok := l.hosts[endpoint.URLString]
		if !ok || !l.leaves(host, endpoint, now) {
			continue
		}
		enough := enoughOn(ctx, endpoint)
		if wouldDo(enough, host.back.model) {
			continue
		}
		for _, name := range modelCandidates(ctx, endpoint) {
			model := normaliseModelName(name)
			if _, loaded := host.loaded[model]; loaded {
				l.noteNeed(host, model, enough, now)
			}
		}
	}
}
