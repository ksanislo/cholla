package balancer

import (
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

// placeOptions narrows what selectPlace may choose.
type placeOptions struct {
	// blocked endpoints are not chosen, but a model loaded on one still counts as loaded.
	blocked func(*domain.Endpoint) bool
	// evictBusy allows taking the place of a model that is running requests.
	evictBusy bool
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
			return opts.blocked(e) || !p.hasRoom(ctx, e)
		})
		if len(free) == 0 {
			return nil
		}
		return p.selectByPriority(free)
	}

	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidates := make([]swapCandidate, 0, len(endpoints))
	for _, endpoint := range endpoints {
		candidate := p.swapCandidate(ctx, l, endpoint, now)
		candidate.blocked = opts.blocked(endpoint)
		candidates = append(candidates, candidate)
	}
	picked := rankPlaces(candidates, opts.evictBusy)
	if len(picked) == 0 {
		return nil
	}
	chosen := p.selectByPriority(picked)
	l.record(ctx, chosen, now)
	return chosen
}

// rankPlaces is rankSwapCandidates without the steps that go over a limit. In their stead
// it returns nothing, which means wait: for the model where it is loaded, and otherwise
// for models in use to fall idle.
func rankPlaces(candidates []swapCandidate, evictBusy bool) []*domain.Endpoint {
	steps := []func(*swapCandidate) bool{
		func(c *swapCandidate) bool { return c.hot },
		func(c *swapCandidate) bool { return !c.occupied },
		func(c *swapCandidate) bool { return !c.inUse },
	}
	for _, matches := range steps {
		var picked []*domain.Endpoint
		for i := range candidates {
			if c := &candidates[i]; c.under(0) && matches(c) {
				picked = append(picked, c.endpoint)
			}
		}
		if len(picked) > 0 {
			return picked
		}
	}
	if slices.ContainsFunc(candidates, func(c swapCandidate) bool { return c.hot }) {
		return nil
	}
	if !evictBusy {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(c swapCandidate) bool { return c.busy })
	}
	return leastRecentWithSlot(candidates)
}

// takePinned is selectPlace for a conversation's own endpoint. It returns false when there
// is no free place.
func (p *PrioritySelector) takePinned(ctx context.Context, endpoint *domain.Endpoint) bool {
	if !p.weighsModels(ctx, []*domain.Endpoint{endpoint}) {
		if !p.hasRoom(ctx, endpoint) {
			return false
		}
		p.ObservePinned(ctx, endpoint)
		return true
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidate := p.swapCandidate(ctx, l, endpoint, now)
	if !candidate.under(0) {
		return false
	}
	l.record(ctx, endpoint, now)
	return true
}
