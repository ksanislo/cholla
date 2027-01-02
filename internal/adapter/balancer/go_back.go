package balancer

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// goingBack is about an endpoint that has a better model than the one it is to go back to. Once
// nothing has needed that for downgradeAfter, the model it is to go back to takes its place, also
// if nobody asks.
type goingBack struct {
	// rest is until when the endpoint is left alone, since the last try has failed.
	rest time.Time
	left time.Time
	had  map[string]struct{}
	// model is the one it is to go back to, name as the endpoint spells it, or "" if it cannot have
	// it. home is set when that is the default model there.
	model, name string
	guard       returnGuard
	tier        int
	home        bool
	// leaving is set from when the turn of the endpoint has come, which was at left. It had the
	// models of had then.
	leaving bool
}

// returnGuard makes an endpoint keep its better model for longer if that came back soon after it
// had been replaced. Whatever the reason is that nobody has thought of, it then costs a few loads
// and not one each time.
type returnGuard struct {
	// replaced is when a worse one of tier took its place, or was sent for as long as it is not
	// there, until it is known what came of that.
	replaced time.Time
	name     string // of the endpoint, for the log
	// wait replaces downgradeAfter if it is longer.
	wait time.Duration
	tier int
	news bool // wait has changed since the last line in the log
}

// maxReturnWait is as long as an endpoint keeps its better model at most, unless more is configured.
const maxReturnWait = 4 * time.Hour

// waitOf is for how long nothing must have needed the better model of a host.
func (l *LoadedModels) waitOf(h *hostModels) time.Duration {
	return max(l.downgradeAfter, h.back.guard.wait)
}

// noteReplaced records that a better model is about to make room only because nothing has needed it.
// The caller holds the lock.
func (l *LoadedModels) noteReplaced(c *swapCandidate, now time.Time) {
	host := l.host(c.endpoint.URLString)
	tier, ranked := l.tierOf(c.model)
	if c.occupied && ranked && (c.downgrade || host.back.leaving && normaliseModelName(c.model) == host.back.model) {
		host.back.guard.replaced, host.back.guard.tier, host.back.guard.name = now, tier, c.endpoint.Name
	}
}

// noteReturn doubles the wait if model, which the host has just loaded, shows that it has given up
// a better one too early. The caller holds the lock.
func (l *LoadedModels) noteReturn(h *hostModels, model string, now time.Time) {
	guard := &h.back.guard
	tier, ranked := l.tierOf(model)
	if guard.replaced.IsZero() || !ranked || tier > guard.tier {
		return
	}
	if tier == guard.tier {
		guard.replaced = now // the time that the load took does not count
		return
	}
	if wait := l.waitOf(h); now.Sub(guard.replaced) <= wait {
		guard.wait, guard.news = max(wait, min(2*wait, maxReturnWait)), true
	}
	guard.replaced = time.Time{}
}

// settleReturns ends the longer wait of hosts that have stayed with the worse model, and says what
// has changed. The caller holds the lock.
func (p *PrioritySelector) settleReturns(now time.Time) {
	l := p.loadedModels
	for _, host := range l.hosts {
		guard := &host.back.guard
		if !guard.replaced.IsZero() && now.Sub(guard.replaced) > l.waitOf(host) {
			guard.news = guard.wait > l.downgradeAfter
			guard.replaced, guard.wait = time.Time{}, 0
		}
		if guard.news && p.logger != nil {
			p.logger.Info("How long an endpoint keeps a better model that nothing needs has changed: it is doubled if that model is loaded again soon after it was replaced, and back to normal if not",
				"endpoint", guard.name, "now", l.waitOf(host).String(), "normally", l.downgradeAfter.String())
		}
		guard.news = false
	}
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

// GoingBack is the endpoint that is to load the model it had chosen in place of a better one.
type GoingBack struct {
	LastNeeded time.Time
	Endpoint   *domain.Endpoint
	Model      string
	// Default is set when Model is the default model of the endpoint, which is what a request for
	// it is sent as. Otherwise the model is named itself.
	Default bool
	State   GoingBackState
}

// before compares two whose turn could come: one that can go now is first, then the one that has
// waited the longest.
func (g *GoingBack) before(other *GoingBack) bool {
	return cmp.Or(cmp.Compare(other.State, g.State), g.LastNeeded.Compare(other.LastNeeded)) < 0
}

// GoBack looks for an endpoint whose better model nothing has needed for long enough. ctx is that
// of a request for the default model, which may go to endpoints. From then on requests that need
// no more than the model it is to go back to do not go to the better one there. Only one endpoint at a time
// has its turn, so that not all of them load at once. Those in asked have such a request already,
// and do not get another before it is known what came of that.
func (p *PrioritySelector) GoBack(ctx context.Context, endpoints []*domain.Endpoint, asked ...*domain.Endpoint) GoingBack {
	l := p.loadedModels
	if l == nil {
		return GoingBack{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.setTargets(ctx, endpoints, p.elsewhere(l, endpoints))
	p.settleReturns(now)

	var next, ready, waiting GoingBack
	for _, endpoint := range endpoints {
		host := l.host(endpoint.URLString)
		if endpoint.Peer || host.back.model == "" {
			continue
		}
		active := p.activeRequests(endpoint)
		host.expire(now, active, endpoint.Availability)
		if endpoint.Availability.Withheld() {
			host.back.leaving = false // it holds up none of the others
			continue
		}
		if _, coming := host.pending[host.back.model]; host.back.leaving && coming {
			return GoingBack{Endpoint: endpoint, Model: host.back.name, Default: host.back.home, State: GoingBackLoading}
		}
		last, ok := l.goesBack(host, endpoint, now)
		if !ok || now.Sub(last) < l.waitOf(host) || endpoint.Availability.Paused() != "" {
			host.back.leaving = false
			continue
		}
		has := slices.ContainsFunc(asked, func(e *domain.Endpoint) bool { return e.URLString == endpoint.URLString })
		if has && !host.back.leaving {
			continue
		}
		state := GoingBackReady
		if has || active > 0 || endpoint.Availability.Queued() > 0 {
			state = GoingBackWaiting
		}
		found := GoingBack{Endpoint: endpoint, Model: host.back.name, Default: host.back.home, State: state, LastNeeded: last}
		if host.back.leaving {
			if state == GoingBackReady {
				ready = found
			} else {
				waiting = found
			}
			continue
		}
		if next.Endpoint == nil || found.before(&next) {
			next = found
		}
	}
	switch {
	case ready.Endpoint != nil:
		return ready // only now, as another may be loading
	case waiting.Endpoint != nil && next.State != GoingBackReady:
		// While one waits for its running answers, which may take long, another may go that has
		// none. Two that wait would be two with places that nobody gets.
		return waiting
	case next.Endpoint != nil:
		p.beginTurn(next, now)
	}
	return next
}

// beginTurn notes that the turn of an endpoint has come. The caller holds the lock.
func (p *PrioritySelector) beginTurn(next GoingBack, now time.Time) {
	l := p.loadedModels
	host := l.host(next.Endpoint.URLString)
	host.back.leaving, host.back.left, host.back.had = true, now, host.loaded
	if p.logger != nil {
		p.logger.Info("Endpoint will go back: for long enough no request has needed the better one",
			"endpoint", next.Endpoint.Name, "model", next.Model, "replaces", slices.Sorted(maps.Keys(host.loaded)),
			"last_needed", next.LastNeeded.Format(time.RFC3339), "after", l.waitOf(host).String())
	}
}

// elsewhere reports whether one of the endpoints other than self already has model loaded with a
// place free for another request, so that self need not load it too.
func (p *PrioritySelector) elsewhere(l *LoadedModels, endpoints []*domain.Endpoint) func(*domain.Endpoint, string) bool {
	return func(self *domain.Endpoint, model string) bool {
		loaded := normaliseModelName(model)
		for _, other := range endpoints {
			if other.URLString == self.URLString || other.Peer || p.surelyFull(other) {
				continue
			}
			if host, ok := l.hosts[other.URLString]; ok {
				if _, held := host.loaded[loaded]; held {
					return true
				}
			}
		}
		return false
	}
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
		if last, known := host.lastNeeded(model, host.back.model, now); ranked && known && tier < host.back.tier && now.Sub(last) < l.waitOf(host) {
			return true
		}
	}
	return false
}

// ForgetLoad says that endpoint is not to load model any more, where somebody else has it load
// another or use what it has. Requests would go on waiting for it otherwise.
func (p *PrioritySelector) ForgetLoad(endpoint *domain.Endpoint, model string) {
	if l := p.loadedModels; l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.forgetLoad(l.host(endpoint.URLString), endpoint, normaliseModelName(model))
	}
}

// forgetLoad is ForgetLoad under the lock. What the endpoint itself says counts more.
func (l *LoadedModels) forgetLoad(host *hostModels, endpoint *domain.Endpoint, model string) {
	report := endpoint.Availability.Report()
	if _, starting := host.starting[model]; starting || report != nil && report.Paused != "" && normaliseModelName(report.Coming) == model {
		return
	}
	delete(host.pending, model)
	endpoint.Availability.ForgetLoad(model)
}

// GoBackFailed leaves endpoint alone for a while. If it has a better model all the same, that was
// loaded for somebody at once, or has never gone, and is kept as if it had just come.
func (p *PrioritySelector) GoBackFailed(endpoint *domain.Endpoint) {
	if l := p.loadedModels; l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		host, now := l.host(endpoint.URLString), time.Now()
		host.back.rest, host.back.leaving = now.Add(domain.FailedLoadPause), false
		for model := range host.loaded {
			if tier, ranked := l.tierOf(plainName(endpoint, model)); ranked && tier < host.back.tier {
				l.noteReturn(host, model, now)
				host.since[model] = now
				l.forgetLoad(host, endpoint, host.back.model)
			}
		}
	}
}

// backTo is the model an endpoint is to go back to, and whether that is its default one.
type backTo struct {
	model string
	home  bool
}

// setTargets works out the model each endpoint is to go back to: the best of those that requests
// needed lately that it could load, or its default model. elsewhere is asked about a model that
// another of our own hosts already has with a place free. The caller holds the lock.
func (l *LoadedModels) setTargets(ctx context.Context, endpoints []*domain.Endpoint, elsewhere func(*domain.Endpoint, string) bool) {
	choice := constants.GetModelChoice(ctx)
	now := time.Now()
	targets := make(map[string]backTo, len(endpoints))
	for _, endpoint := range endpoints {
		if choice.Levels() == nil || l.downgradeAfter <= 0 || endpoint.Peer || endpoint.Availability.NeedsLoaded() {
			continue
		}
		model, _, _ := choice.PickAmong(endpoint.URLString, func(string) bool { return false }, endpoint.Availability.MayLoad)
		if model == "" || l.loadsAlongside(model) {
			continue
		}
		target := backTo{model: model, home: true}
		if needed := l.bestRecent(endpoint, mayAskFor(choice, endpoint), now, elsewhere); needed != "" && config.QualityModelKey(needed) != config.QualityModelKey(model) {
			target = backTo{model: needed}
		}
		targets[endpoint.URLString] = target
	}
	for url, host := range l.hosts {
		target := targets[url]
		tier, ranked := l.tierOf(target.model)
		if !ranked {
			host.back.model, host.back.name, host.back.leaving, host.back.home = "", "", false, false
			continue
		}
		if host.back.leaving && host.back.model != "" {
			continue // what it is on its way to is settled, and a request for it may be running
		}
		host.back.model, host.back.name, host.back.tier, host.back.home = normaliseModelName(target.model), target.model, tier, target.home
	}
}

// mayAskFor is the models that endpoint may be asked for by the request that decides where it goes
// back, by config.QualityModelKey. What was needed is noted for the whole fleet, while what a host
// can be asked for is its own.
func mayAskFor(choice *domain.ModelChoice, endpoint *domain.Endpoint) map[string]struct{} {
	names := choice.Candidates(endpoint.URLString)
	asked := make(map[string]struct{}, len(names))
	for _, name := range names {
		asked[config.QualityModelKey(name)] = struct{}{}
	}
	return asked
}

// bestRecent is the highest-ranked model that requests needed within recentNeed and that endpoint
// could load, or "" when the default model is the one to go to. The caller holds the lock.
func (l *LoadedModels) bestRecent(endpoint *domain.Endpoint, asked map[string]struct{}, now time.Time, elsewhere func(*domain.Endpoint, string) bool) string {
	if l.recentNeed <= 0 {
		return ""
	}
	best, tier := "", -1
	for _, r := range l.recent {
		if now.Sub(r.at) > l.recentNeed {
			continue
		}
		key := config.QualityModelKey(r.name)
		rank, ranked := l.tierOf(r.name)
		if !ranked || l.loadsAlongside(r.name) || !endpoint.Availability.MayLoad(r.name) ||
			endpoint.Availability.DeclinedLoadSince(r.name, now.Add(-domain.FailedLoadPause)) {
			continue
		}
		// Nothing here could ever have asked this host for it, as where the hosts do not carry the
		// same models. Such a request could not be served, and the host would rest for nothing.
		if _, could := asked[key]; !could {
			continue
		}
		// Another of our own hosts has it with a place free, so this one need not load it too.
		if elsewhere != nil && elsewhere(endpoint, r.name) {
			continue
		}
		// Two of one tier are told apart by their name: the map has no order of its own, and the
		// target would otherwise change from one turn to the next.
		if best != "" && (rank > tier || rank == tier && key > config.QualityModelKey(best)) {
			continue
		}
		best, tier = r.name, rank
	}
	return best
}

// goesBack returns when a request last needed more than the model an endpoint is to go back to, or
// when what it has loaded was. ok is false for all others. The caller holds the lock.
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

// leaves reports whether the endpoint is to get no more requests that the model it is to go back to
// would do for. A call for the better one in the meantime ends that at once. The caller holds the lock.
func (l *LoadedModels) leaves(host *hostModels, endpoint *domain.Endpoint, now time.Time) bool {
	if !host.back.leaving {
		return false
	}
	last, ok := l.goesBack(host, endpoint, now)
	return ok && now.Sub(last) >= l.waitOf(host)
}

// makeRoom has c load what it asks for, once the better model there has stopped, if it needs no
// better one than the model that host is to go back to. The caller holds the lock.
func (p *PrioritySelector) makeRoom(ctx context.Context, c *swapCandidate, host *hostModels, now time.Time) {
	l := p.loadedModels
	if !l.leaves(host, c.endpoint, now) {
		return
	}
	c.inUse = c.busy // a chat that was here a moment ago goes on with another model
	levels := constants.GetModelChoice(ctx).Levels()
	if !c.hot || levels == nil || l.loadsAlongside(c.model) || !wouldDo(enoughOn(ctx, c.endpoint), host.back.model) {
		return
	}
	// The model the host is on its way to, and not the one another request for the default model
	// would get: two different models there at once is the two loads this is meant to end.
	wanted := host.back.name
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
