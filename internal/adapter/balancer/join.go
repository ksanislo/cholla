package balancer

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// goBackMargin is how many points below an endpoint's mark the others must be before its
// conversations go back to them. A single request that ends would otherwise move one.
const goBackMargin = 10

// fill is how much of an endpoint a request finds in use.
type fill struct {
	used, places int64
	unlimited    bool
	// loads is set when the endpoint would first have to load the model.
	loads bool
}

// emptierThan compares shares without rounding. They say nothing about which endpoint
// should load a model, so then none is emptier.
func (f fill) emptierThan(other fill) bool {
	switch {
	case f.loads || other.loads:
		return false
	case f.unlimited || other.unlimited:
		return f.unlimited && !other.unlimited
	default:
		return f.used*other.places < other.used*f.places
	}
}

// newFill leaves out the places that are kept from the request.
func newFill(used, limit, kept int64) fill {
	return fill{used: used, places: max(1, limit-kept), unlimited: limit <= 0}
}

// joinView is what counts of an endpoint when another one asks whether it may join.
type joinView struct {
	endpoint *domain.Endpoint
	fill     fill
	// usable is set when the request could be answered there, were there a place.
	usable bool
}

func anyJoins(endpoints []*domain.Endpoint) bool {
	return slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.JoinAtPercent > 0 })
}

// othersReach reports whether the usable endpoints with a higher priority than joiner are in
// use to percent, all their places taken together. Without any it is true.
func othersReach(joiner *domain.Endpoint, views []joinView, percent int) bool {
	used, places, limited := filled(views, func(v *joinView) bool { return v.usable && v.endpoint.Priority > joiner.Priority })
	return limited && used*100 >= int64(percent)*places
}

// filled adds up the places of the endpoints that count. limited is false if one of them has no
// limit, and so is never full.
func filled(views []joinView, counts func(*joinView) bool) (used, places int64, limited bool) {
	for i := range views {
		v := &views[i]
		if !counts(v) {
			continue
		}
		if v.fill.unlimited {
			return 0, 0, false
		}
		used, places = used+v.fill.used, places+v.fill.places
	}
	return used, places, true
}

// heldBack returns the endpoints that get no new conversation yet, because those with a
// higher priority are not filled as far as join_at_percent says.
func heldBack(views []joinView) []*domain.Endpoint {
	var held []*domain.Endpoint
	for i := range views {
		if e := views[i].endpoint; e.JoinAtPercent > 0 && !mayJoin(views[i], views) {
			held = append(held, e)
		}
	}
	return held
}

// mayJoin reports whether the usable endpoints with a higher priority than self are in use
// to the share at which its next free place opens.
//
// An endpoint fills up one place at a time rather than all at once, so that two chats at
// once do not make a slow host slow for both: place k of n opens once those before it are
// J + (100-J)*(k-1)/(n-1) full, k counting what runs there now plus this one. With a single
// place, or with no limit at all, that mark is J alone, as it has always been.
func mayJoin(self joinView, views []joinView) bool {
	used, places, limited := filled(views, func(v *joinView) bool { return v.usable && v.endpoint.Priority > self.endpoint.Priority })
	if !limited {
		return false
	}
	steps := max(1, self.fill.places-1)
	// The share as points over steps, so that n places of J compare without rounding.
	points := int64(self.endpoint.JoinAtPercent) * steps
	if taken := min(self.fill.used, steps); taken > 0 && self.fill.places > 1 && !self.fill.unlimited {
		points += int64(100-self.endpoint.JoinAtPercent) * taken
	}
	return used*100*steps >= points*places
}

// holdBack blocks the candidates that may not join yet.
func holdBack(candidates []swapCandidate) {
	if !slices.ContainsFunc(candidates, func(c swapCandidate) bool { return c.endpoint.JoinAtPercent > 0 }) {
		return
	}
	held := heldBack(joinViews(candidates))
	for i := range candidates {
		if c := &candidates[i]; slices.Contains(held, c.endpoint) {
			c.blocked, c.heldBack = true, !c.blocked
		}
	}
}

func joinViews(candidates []swapCandidate) []joinView {
	views := make([]joinView, 0, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		views = append(views, joinView{endpoint: c.endpoint, fill: c.fill, usable: c.holds && !c.blocked && !c.unfit})
	}
	return views
}

// withoutHeldBack is holdBack for when nothing is known about loaded models. usable are the
// endpoints that could answer, full ones included.
func (p *PrioritySelector) withoutHeldBack(ctx context.Context, free, usable []*domain.Endpoint) []*domain.Endpoint {
	if !anyJoins(free) {
		return free
	}
	fillOf := p.wantedFill(ctx)
	views := make([]joinView, 0, len(usable))
	for _, endpoint := range usable {
		views = append(views, joinView{endpoint: endpoint, fill: fillOf(endpoint), usable: true})
	}
	held := heldBack(views)
	return slices.DeleteFunc(free, func(e *domain.Endpoint) bool { return slices.Contains(held, e) })
}

// wantedFill is what each endpoint is filled to when nothing is known about loaded models.
func (p *PrioritySelector) wantedFill(ctx context.Context) func(*domain.Endpoint) fill {
	return func(endpoint *domain.Endpoint) fill {
		limit := p.activeLimit(endpoint, requestedModel(ctx, endpoint))
		return newFill(p.activeRequests(endpoint), limit, p.kept(ctx, endpoint, limit))
	}
}

func candidateFill(candidates []swapCandidate) func(*domain.Endpoint) fill {
	return func(endpoint *domain.Endpoint) fill {
		for i := range candidates {
			if candidates[i].endpoint == endpoint {
				f := candidates[i].fill
				f.loads = !candidates[i].holds
				return f
			}
		}
		return fill{unlimited: true}
	}
}

// selectJoined picks among endpoints of which some have joined those with a higher priority:
// such a one is taken when it is emptier than the choice without it. Among several of them
// the priority decides, as it does everywhere else, and also when the model has to be loaded.
// sorted has the highest priority first.
func (p *PrioritySelector) selectJoined(sorted []*domain.Endpoint, model func(*domain.Endpoint) string, fillOf func(*domain.Endpoint) fill) *domain.Endpoint {
	var chosen *domain.Endpoint
	for len(sorted) > 0 {
		n := slices.IndexFunc(sorted, func(e *domain.Endpoint) bool { return e.Priority != sorted[0].Priority })
		if n < 0 {
			n = len(sorted)
		}
		next := p.weightedSelect(p.leastBusy(sorted[:n], model))
		sorted = sorted[n:]
		if chosen == nil || (next.JoinAtPercent > 0 && chosen.JoinAtPercent == 0 && fillOf(next).emptierThan(fillOf(chosen))) {
			chosen = next
		}
	}
	return chosen
}

// maySendBack reports whether the endpoints with a higher priority than pinned have so much
// room again that its conversations may go back to them.
func (p *PrioritySelector) maySendBack(ctx context.Context, pinned *domain.Endpoint, endpoints []*domain.Endpoint, blocked func(*domain.Endpoint) bool) bool {
	if pinned.JoinAtPercent <= 0 {
		return true
	}
	l := p.loadedModels
	if l == nil || constants.GetModelChoice(ctx) == nil && requestedModel(ctx, pinned) == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidates := make([]swapCandidate, 0, len(endpoints))
	for _, endpoint := range endpoints {
		c := p.swapCandidate(ctx, l, endpoint, now)
		c.blocked = blocked(endpoint)
		candidates = append(candidates, c)
	}
	return !othersReach(pinned, joinViews(candidates), pinned.JoinAtPercent-goBackMargin)
}
