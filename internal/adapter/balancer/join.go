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

// mostHalves is beyond how many halvings of a mark the share is full for any number of places
// there is.
const mostHalves = 20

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

// waits reports whether the endpoint opens its places one at a time, and so waits for the
// endpoints of another class to fill before its second and further places are used.
func waits(e *domain.Endpoint) bool { return e.JoinAtPercent > 0 || e.LoadClass.Waits() }

// after reports whether a stands behind b in the order the classes give: a class comes after
// those before it, and within a class the lower priority stands behind, as it always has.
func after(a, b *domain.Endpoint) bool {
	if rank := a.LoadClass.Rank() - b.LoadClass.Rank(); rank != 0 {
		return rank > 0
	}
	return a.Priority < b.Priority
}

// counts reports whether v is among the endpoints that decide whether self may take a new
// chat: those that stand before it, and for the front-loaded only the normal ones, which are
// what its marks are the mirror of. Endpoints of its own class do not count, since those share
// the work equally.
func counts(v, self *domain.Endpoint) bool {
	if self.LoadClass == domain.ClassFrontLoaded {
		return v.LoadClass.Rank() == domain.ClassNormal.Rank()
	}
	return after(self, v)
}

// classMark is where a class opens its first place, in per cent of the places of the others.
func classMark(class domain.LoadClass) int {
	switch class {
	case domain.ClassRearLoaded:
		return 50 // what join_at_percent 50 has always meant
	case domain.ClassAllLast:
		return 100
	default:
		return 0
	}
}

// joinMark is the share of the endpoints before it that an endpoint waits for before it takes a
// new chat: the mark of a waiting rear class, or the endpoint's own join_at_percent. It is what
// makes a class behave in every way as the number it stands in for would, so that swapping the
// number for the word changes nothing.
func joinMark(e *domain.Endpoint) int {
	if mark := classMark(e.LoadClass); mark > 0 {
		return mark
	}
	return e.JoinAtPercent
}

func anyWaits(endpoints []*domain.Endpoint) bool {
	return slices.ContainsFunc(endpoints, waits)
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

// heldBack returns the endpoints that get no new conversation yet, because those that decide
// its mark are not filled as far as join_at_percent or its class says.
func heldBack(views []joinView) []*domain.Endpoint {
	var held []*domain.Endpoint
	for i := range views {
		if e := views[i].endpoint; waits(e) && !mayJoin(views[i], views) {
			held = append(held, e)
		}
	}
	// A class never leaves a request with nowhere to go: where the marks would hold back
	// every endpoint that could answer the request, none of them is.
	if len(held) > 0 && !slices.ContainsFunc(views, func(v joinView) bool {
		return v.usable && !slices.Contains(held, v.endpoint)
	}) {
		return nil
	}
	return held
}

// mayJoin reports whether the endpoints that decide self are in use to the share at which its
// next free place opens.
//
// An endpoint fills up one place at a time rather than all at once, since every further chat
// makes a slow host slower for all of them. The first place opens at join_at_percent and each
// further one halfway from there to full, so 50, 75 and 87.5 per cent, and the last one only
// when the others are full. With a single place, or with no limit at all, there is only the
// first mark.
//
// The classes are the same marks in words: rear-loaded waits for 50 per cent of those before
// it and all-last for all of them, and front-loaded is the mirror, opening at 0, then
// 50 / 2^(n-k) per cent of the normal ones, and 50 for its last place.
func mayJoin(self joinView, views []joinView) bool {
	used, places, limited := filled(views, func(v *joinView) bool { return v.usable && counts(v.endpoint, self.endpoint) })
	if !limited {
		return false
	}
	taken := self.fill.used
	if self.fill.unlimited || self.fill.places <= 1 {
		taken = 0
	}
	if self.endpoint.LoadClass == domain.ClassFrontLoaded {
		// Without rounding: used/places is at least one in 2^(halves+1).
		halves := min(max(self.fill.places-1-taken, 0), mostHalves)
		return taken <= 0 || used<<(halves+1) >= places
	}
	percent := joinMark(self.endpoint)
	// Beyond so many halves the mark is full for any number of places there is.
	if taken > 0 && taken >= min(self.fill.places-1, mostHalves) {
		return used >= places
	}
	// What is free may be (100-J) per cent, halved for each place taken, without rounding.
	return (places-used)*100<<max(taken, 0) <= int64(100-percent)*places
}

// holdBack blocks the candidates that may not join yet.
func holdBack(candidates []swapCandidate) {
	if !slices.ContainsFunc(candidates, func(c swapCandidate) bool { return waits(c.endpoint) }) {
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
	if !anyWaits(free) {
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

// sameTier reports whether two endpoints are chosen between alike: one class and one
// priority. Within a tier the emptiest goes first, and several endpoints of one class share
// equally, as the plan of the classes says.
func sameTier(a, b *domain.Endpoint) bool {
	return a.LoadClass.Rank() == b.LoadClass.Rank() && a.Priority == b.Priority
}

// selectJoined picks among endpoints of which some have joined those with a higher priority. One
// that has joined with a join_at_percent is taken over the choice without one when it is emptier
// than it. A classed endpoint carries no join_at_percent, so the replacement never fires for it
// and the order of the classes decides among those. Among several of the joined the priority
// decides, as it does everywhere else, and also when the model has to be loaded. sorted has the
// highest priority first.
func (p *PrioritySelector) selectJoined(sorted []*domain.Endpoint, model func(*domain.Endpoint) string, fillOf func(*domain.Endpoint) fill) *domain.Endpoint {
	var chosen *domain.Endpoint
	for len(sorted) > 0 {
		n := slices.IndexFunc(sorted, func(e *domain.Endpoint) bool { return !sameTier(e, sorted[0]) })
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
// room again that its conversations may go back to them. A pinned endpoint of a waiting class
// is gated by its class's mark, as one with the matching join_at_percent is.
func (p *PrioritySelector) maySendBack(ctx context.Context, pinned *domain.Endpoint, endpoints []*domain.Endpoint, blocked func(*domain.Endpoint) bool) bool {
	mark := joinMark(pinned)
	if mark <= 0 {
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
	return !othersReach(pinned, joinViews(candidates), mark-goBackMargin)
}
