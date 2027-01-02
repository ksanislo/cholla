package balancer

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// aheadLoad is a load that this Olla has asked an empty endpoint for by itself, so that no
// client waits for it.
type aheadLoad struct {
	began, ended time.Time // ended is zero until the endpoint has answered
	model        string
	failed       bool
	// worked is set once the endpoint has said that it has the model.
	worked bool
}

// loadedAheadPause is how long an endpoint is not loaded ahead again after that has worked. One
// that unloads after a few quiet minutes would otherwise be loaded dozens of times a day.
const loadedAheadPause = time.Hour

// LoadEmptyAt makes empty endpoints load a model once the loaded ones that come before them are
// in use to percent. 0 leaves them empty until a request finds no place on a loaded one.
func (l *LoadedModels) LoadEmptyAt(percent int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadEmptyAt = percent
}

// loadingAhead returns the model that the endpoint is loading without a client waiting, or "".
func (h *hostModels) loadingAhead(now time.Time) string {
	a := &h.ahead
	_, starting := h.starting[a.model]
	switch {
	case a.model == "" || h.reports(a.model):
		return ""
	case starting && now.Sub(a.began) <= pendingLoadMax:
		return a.model // whatever has become of the request that made it load
	case a.ended.IsZero() && now.Sub(a.began) <= pendingLoadMax:
		return a.model
	case !a.ended.IsZero() && !h.reportedAt.After(a.ended) && now.Sub(a.ended) <= loadedStateTTL:
		return a.model // its next report tells what came of it
	}
	return ""
}

// noteReport takes in whether the endpoint has just said that it has the model loaded. What it
// says long after the request may be the work of another one.
func (a *aheadLoad) noteReport(loaded bool, now time.Time) {
	if loaded && !a.failed && !a.ended.IsZero() && now.Sub(a.began) <= pendingLoadMax {
		a.worked = true
	}
}

// triedAhead reports whether the last such load was too recent for another one.
func (h *hostModels) triedAhead(now time.Time) bool {
	a := &h.ahead
	if a.ended.IsZero() {
		return a.model != "" && now.Sub(a.began) <= pendingLoadMax
	}
	if a.worked {
		return now.Sub(a.ended) < loadedAheadPause
	}
	return now.Sub(a.ended) < domain.FailedLoadPause
}

// noteAhead makes an endpoint that is loading ahead count as what it still is: empty for
// requests for the model, which had better go where it is loaded, and taken for all others,
// which would end the load.
func (h *hostModels) noteAhead(c *swapCandidate, now time.Time) {
	model := h.loadingAhead(now)
	switch {
	case model == "":
	case normaliseModelName(c.model) == model:
		c.ahead = true
		c.hot, c.holds, c.reported, c.occupied, c.cost = false, false, false, false, 0
	case !c.hot && !c.endpoint.Peer:
		c.occupied, c.inUse, c.busy, c.replaces = true, true, true, []string{model}
	}
}

// loadAhead finds an empty endpoint whose turn it would be if it had the model loaded, and asks
// for the load through the request's domain.LoadAhead. chosen is where the request itself goes,
// which this does not change. The caller holds the lock.
func (p *PrioritySelector) loadAhead(ctx context.Context, candidates []swapCandidate, chosen *domain.Endpoint, now time.Time) {
	l, ahead := p.loadedModels, domain.LoadAheadFrom(ctx)
	if ahead == nil || l.loadEmptyAt <= 0 {
		return
	}
	at := slices.IndexFunc(candidates, func(c swapCandidate) bool { return c.endpoint == chosen })
	if at < 0 || !candidates[at].hot {
		return // the request causes a load itself
	}
	var views []joinView
	var found *swapCandidate
	for i := range candidates {
		c := &candidates[i]
		if !p.mayLoadAhead(ctx, c, &candidates[at], now) {
			continue
		}
		if views == nil {
			views = aheadViews(candidates)
		}
		if l.dueToLoad(c.endpoint, chosen, views) && (found == nil || loadsBefore(c, found)) {
			found = c
		}
	}
	if found == nil {
		return
	}
	host := l.host(found.endpoint.URLString)
	host.ahead = aheadLoad{began: now, model: normaliseModelName(found.model)}
	if found.endpoint.Peer {
		host.peer.sent = append(host.peer.sent, now)
	}
	ahead.Endpoint, ahead.Model = found.endpoint, found.model
	ahead.Done = func(failed bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if host.ahead.began.Equal(now) {
			host.ahead.ended, host.ahead.failed = time.Now(), failed
		}
	}
}

// loadsBefore reports whether x rather than y is to load next: the one that would take the chat
// first, which is the earlier in the order the classes and the priorities give, and on a tie the
// one that loads the quicker.
func loadsBefore(x, y *swapCandidate) bool {
	if after(x.endpoint, y.endpoint) {
		return false
	}
	if after(y.endpoint, x.endpoint) {
		return true
	}
	return x.loadTime > 0 && x.loadTime < y.loadTime
}

// mayLoadAhead reports whether c is an empty endpoint that could load a model which requests
// like this one would then use. chosen has one loaded.
func (p *PrioritySelector) mayLoadAhead(ctx context.Context, c, chosen *swapCandidate, now time.Time) bool {
	host, said := p.loadedModels.host(c.endpoint.URLString), c.endpoint.Availability
	switch {
	case c.hot || c.occupied || c.unfit || c.model == "" || c.barred():
		return false
	case c.limit > 0 && c.active+c.kept >= c.limit:
		return false
	case !host.known(now) || host.triedAhead(now) || p.loadedModels.loadsAlongside(c.model):
		return false
	case said.NeedsLoaded() || !said.MayLoad(c.model) || said.DeclinedLoadSince(c.model, now.Add(-domain.FailedLoadPause)):
		return false
	}
	if c.endpoint.Peer {
		// One that does not say whether the model is loaded may have it.
		offered := host.peer.model(c.model)
		if offered == nil || offered.Loaded == nil || *offered.Loaded {
			return false
		}
	} else if len(host.loaded) > 0 || len(host.pending) > 0 || c.busy {
		return false
	}
	if choice := constants.GetModelChoice(ctx); choice.Levels() != nil && choice.Cost(c.model) > chosen.cost {
		return false // requests would go on preferring the model that is loaded now
	}
	prefers := func(e *domain.Endpoint) bool {
		return slices.ContainsFunc(domain.RequestTaskFrom(ctx).PreferHosts, func(name string) bool { return strings.EqualFold(name, e.Name) })
	}
	return !prefers(chosen.endpoint) || prefers(c.endpoint)
}

// barred reports whether c must not be used for another reason than that its turn to join has
// not come.
func (c *swapCandidate) barred() bool { return c.blocked && !c.heldBack }

// aheadViews is joinViews with the endpoints that are loading ahead, so that the next one is
// not made to load for work that they are about to take.
func aheadViews(candidates []swapCandidate) []joinView {
	views := make([]joinView, 0, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		view := joinView{endpoint: c.endpoint, fill: c.fill, usable: (c.holds || c.ahead) && !c.barred() && !c.unfit}
		switch {
		case !c.ahead:
		case c.endpoint.Peer:
			view.fill = fill{places: max(1, c.limit-c.active+1)}
		default:
			view.fill.used = max(0, c.fill.used-1) // what makes it load is no work
		}
		views = append(views, view)
	}
	return views
}

// dueToLoad reports whether the usable endpoints before e are filled so far that e is needed:
// to its join_at_percent, or to the first mark of its class, or else to loadEmptyAt, where
// those of the same class and priority count as well. If work goes past e because there is none before it,
// those count. chosen is where the work goes now.
func (l *LoadedModels) dueToLoad(e, chosen *domain.Endpoint, views []joinView) bool {
	percent, alike, mirrors := l.loadEmptyAt, false, false
	switch {
	case e.JoinAtPercent > 0:
		percent = e.JoinAtPercent
	case e.LoadClass == domain.ClassRearLoaded, e.LoadClass == domain.ClassAllLast:
		percent = classMark(e.LoadClass)
	default:
		if after(e, chosen) {
			return false // it would get nothing yet
		}
		// The classes that take new chats at once, and the front-loaded one: its first place
		// opens at once, so it has no mark of its own and loadEmptyAt is the only thing that
		// holds a load ahead back.
		alike = true
		mirrors = e.LoadClass == domain.ClassFrontLoaded
	}
	before := func(v *joinView) bool {
		if alike {
			return v.usable && !after(v.endpoint, e)
		}
		return v.usable && after(e, v.endpoint)
	}
	if !slices.ContainsFunc(views, func(v joinView) bool { return before(&v) }) {
		if mirrors {
			// It is the mirror of the normal ones, so where none of its own class or of those
			// before it can answer the request, they are what its load waits for.
			before = func(v *joinView) bool { return v.usable && v.endpoint.LoadClass.Rank() == domain.ClassNormal.Rank() }
		} else {
			before = func(v *joinView) bool { return v.usable }
		}
	}
	used, places, limited := filled(views, before)
	return limited && places > 0 && used*100 >= int64(percent)*places
}
