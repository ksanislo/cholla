package balancer

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// placeOptions narrows what selectPlace may choose.
type placeOptions struct {
	// blocked endpoints are not chosen, but a model loaded on one still counts as loaded.
	blocked func(*domain.Endpoint) bool
	// suits narrows loadedOnly to certain models, unless it is nil.
	suits func(model string) bool
	// waits is set to what the request waits for if that is a recent chat.
	waits **domain.WaitFor
	// filed is an endpoint that has the conversation in a file, or "". It wins among equals.
	filed string
	// only narrows the choice, unless it is nil. The others still say how full the hosts are.
	only []*domain.Endpoint
	// live lists every endpoint that takes requests, for this one or not.
	live []*domain.Endpoint
	// evictBusy allows taking the place of a model that is running requests.
	evictBusy bool
	// last is the request's last chance. Before it, a choice among levels waits rather than
	// replace a model that somebody has used recently, and it never stops running requests.
	last bool
	// arriving means that an endpoint is loading a model for this request, or for others like
	// it. No other one is to load it too.
	arriving bool
	// loadedOnly considers only endpoints that can answer without a load, by their own reports:
	// a load that is only expected may take minutes, or never come.
	loadedOnly bool
	// look only finds out what would be chosen. Nothing is noted, as nobody goes there yet.
	look bool
	// tokens is how long the prompt is, 0 if unknown.
	tokens int64
}

func (o *placeOptions) mayChoose(endpoint *domain.Endpoint) bool {
	return o.only == nil || slices.Contains(o.only, endpoint)
}

// selectPlace is Select for requests that can wait: it returns nil rather than an endpoint
// without a free place. endpoints are all that could serve the request, full ones included,
// because a model loaded on a full one is worth waiting for.
func (p *PrioritySelector) selectPlace(ctx context.Context, endpoints []*domain.Endpoint, opts placeOptions) *domain.Endpoint {
	if len(endpoints) == 0 {
		return nil
	}
	if !p.weighsModels(ctx, endpoints) {
		free := slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool {
			return opts.blocked(e) || !opts.mayChoose(e) || !p.hasRoom(ctx, e)
		})
		free = p.withoutHeldBack(ctx, free, slices.DeleteFunc(slices.Clone(endpoints), opts.blocked))
		if len(free) == 0 {
			return nil
		}
		return p.selectByPriority(filedAmongEquals(free, opts.filed), wantedModel(ctx), p.wantedFill(ctx))
	}

	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidates := make([]swapCandidate, 0, len(endpoints))
	for _, endpoint := range endpoints {
		candidate := p.swapCandidate(ctx, l, endpoint, now)
		if candidate.unfit {
			continue
		}
		candidate.blocked = candidate.blocked || opts.blocked(endpoint)
		p.considerDowngrade(ctx, &candidate, now)
		candidates = append(candidates, candidate)
	}
	holdBack(candidates)
	for i := range candidates {
		candidates[i].blocked = candidates[i].blocked || !opts.mayChoose(candidates[i].endpoint)
	}
	l.markLastOfTask(candidates, opts.live, now)
	var picked []*domain.Endpoint
	if opts.arriving || opts.loadedOnly {
		picked = cheapest(candidates, func(c *swapCandidate) bool {
			return c.hot && c.under(0) && (c.reported || !opts.loadedOnly) && (opts.suits == nil || opts.suits(c.model))
		})
	} else {
		picked = rankPlaces(candidates, opts.spares(constants.GetModelChoice(ctx).Levels() != nil))
	}
	if len(picked) == 0 {
		if opts.waits != nil {
			*opts.waits = waitFor(candidates)
		}
		return nil
	}
	// The preferences of the task and the order of the day come first: what is left is narrowed
	// by who would speak soonest. The endpoint that has the conversation is told so, as only it
	// is counted as having read any of the prompt.
	picked = p.pickSoonest(ctx, candidates, preferred(ctx, candidates, picked), opts.tokens, opts.filed, opts.look)
	chosen := p.selectByPriority(filedAmongEquals(picked, opts.filed), chosenModel(candidates), candidateFill(candidates))
	if opts.look {
		return chosen
	}
	if !opts.arriving && !opts.loadedOnly {
		p.loadAhead(ctx, candidates, chosen, now)
	}
	p.commit(ctx, candidates, chosen, now)
	return chosen
}

// filedAmongEquals narrows picked to the endpoint with url if none stands before it, which is
// the order the classes and the priorities give.
func filedAmongEquals(picked []*domain.Endpoint, url string) []*domain.Endpoint {
	i := slices.IndexFunc(picked, func(e *domain.Endpoint) bool { return e.URLString == url })
	if i < 0 || slices.ContainsFunc(picked, func(e *domain.Endpoint) bool { return e != picked[i] && after(picked[i], e) }) {
		return picked
	}
	return []*domain.Endpoint{picked[i]}
}

// spares returns which models in use a request must not replace.
func (o *placeOptions) spares(levels bool) func(*swapCandidate) bool {
	switch {
	case levels && !o.last:
		return func(*swapCandidate) bool { return true }
	case levels, !o.evictBusy:
		return func(c *swapCandidate) bool { return c.busy }
	}
	return func(*swapCandidate) bool { return false }
}

// rankPlaces is rankSwapCandidates without the steps that go over a limit. In their stead
// it returns nothing, which means wait: for the model where it is loaded, and otherwise
// for models in use to fall idle.
func rankPlaces(candidates []swapCandidate, spare func(*swapCandidate) bool) []*domain.Endpoint {
	if picked := cheapest(candidates, func(c *swapCandidate) bool { return c.hot && c.under(0) }); len(picked) > 0 {
		return picked
	}
	if picked := emptyWithSlot(candidates); len(picked) > 0 {
		return picked
	}
	if picked := idleWithSlot(candidates); len(picked) > 0 {
		return picked
	}
	if slices.ContainsFunc(candidates, func(c swapCandidate) bool { return c.hot }) {
		return nil
	}
	return leastRecentWithSlot(slices.DeleteFunc(slices.Clone(candidates), func(c swapCandidate) bool { return spare(&c) }))
}

// takePinned is selectPlace for a conversation's own endpoint. It returns false when there
// is no free place.
// With look nothing is noted.
func (p *PrioritySelector) takePinned(ctx context.Context, endpoint *domain.Endpoint, look bool) bool {
	if !p.weighsModels(ctx, []*domain.Endpoint{endpoint}) {
		if !p.hasRoom(ctx, endpoint) {
			return false
		}
		if !look {
			p.ObservePinned(ctx, endpoint)
		}
		return true
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidate := p.swapCandidate(ctx, l, endpoint, now)
	if !candidate.under(0) || candidate.downgrade {
		return false
	}
	if !look {
		p.commit(ctx, []swapCandidate{candidate}, endpoint, now)
	}
	return true
}
