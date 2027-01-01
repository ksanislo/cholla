package balancer

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// A request that names a ranked model may be answered by a better one, but the name comes first:
// a free place with that model, then an endpoint that can load it, and only then a better one that
// is loaded and has a place. Otherwise whoever keeps a better model busy would keep the named one
// from ever being loaded. So everything here works with the named model alone, as if the request
// could have no other, and the others are only looked at where it has found nothing.

// namedFirst makes the request one for the model that it names. It changes nothing for others.
func namedFirst(ctx context.Context) context.Context {
	choice := constants.GetModelChoice(ctx)
	if named := choice.NamedFirst(); named != choice {
		return constants.WithModelChoice(ctx, named)
	}
	return ctx
}

// orBetter makes the request that namedFirst has returned one for the better models, or returns nil
// if it may have none.
func orBetter(ctx context.Context) context.Context {
	if better := constants.GetModelChoice(ctx).Better(); better != nil {
		return constants.WithModelChoice(ctx, better)
	}
	return nil
}

// lacks reports whether endpoint has nothing for the part of the request that is looked at.
func lacks(ctx context.Context, endpoint *domain.Endpoint) bool {
	return constants.GetModelChoice(ctx).Lacks(endpoint.URLString)
}

func withoutLacking(ctx context.Context, endpoints []*domain.Endpoint) []*domain.Endpoint {
	return slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool { return lacks(ctx, e) })
}

// withBetter finds a free place with a better model for a request that namedFirst has returned, or
// nil. endpoints are all that the request may use, and home is where its conversation is, which
// wins among equals.
func (p *PrioritySelector) withBetter(better context.Context, endpoints []*domain.Endpoint, home string, opts placeOptions) *domain.Endpoint {
	if p.loadedModels == nil {
		return nil // nobody knows what is loaded
	}
	opts.loadedOnly, opts.filed = true, home
	endpoint := p.selectPlace(better, withoutLacking(better, endpoints), opts)
	if endpoint != nil && !opts.look {
		p.loadedModels.noteInstead(constants.GetModelChoice(better).Levels().Named, time.Now())
	}
	return endpoint
}

// insteadFor is for how long a better model has answered for one that requests name.
type insteadFor struct{ since, last time.Time }

// insteadEnds is when a name that nobody has used any more starts anew. A person takes less than
// this from one message to the next.
const insteadEnds = 10 * time.Minute

func (l *LoadedModels) noteInstead(named string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	named = normaliseModelName(named)
	if l.instead == nil {
		l.instead = make(map[string]insteadFor, 1)
	}
	known := l.instead[named]
	if now.Sub(known.last) > insteadEnds {
		known.since = now
	}
	known.last = now
	l.instead[named] = known
}

// overdue reports whether the model that the request names has been asked for again and again and
// not been loaded, as the better ones are always in use. Then it is its turn, as it would be if no other could answer.
func (p *PrioritySelector) overdue(ctx context.Context, now time.Time) bool {
	l := p.loadedModels
	if l == nil || orBetter(ctx) == nil {
		return false
	}
	named := constants.GetModelChoice(ctx).Models()
	l.mu.Lock()
	defer l.mu.Unlock()
	known, ok := l.instead[normaliseModelName(named[0])]
	return ok && now.Sub(known.last) <= insteadEnds && now.Sub(known.since) >= busyModelPatience
}

// selectNamed is Select for a request that namedFirst has returned and orBetter has more for.
func (p *PrioritySelector) selectNamed(ctx, better context.Context, routable []*domain.Endpoint) (*domain.Endpoint, error) {
	named := withoutLacking(ctx, routable)
	opts := placeOptions{blocked: func(*domain.Endpoint) bool { return false }}
	look := opts
	look.look = true
	if (len(named) == 0 || !p.overdue(ctx, time.Now())) && p.selectPlace(ctx, named, look) == nil {
		if endpoint := p.withBetter(better, routable, "", opts); endpoint != nil {
			return endpoint, nil
		}
	}
	if len(named) == 0 {
		return nil, errNothingSuitable()
	}
	return p.selectAmong(ctx, named)
}

// placeWithBetter is withBetter for a request that waits. While a host loads the named model, that
// is what it waits for. The caller holds the lock.
func (a *Admission) placeWithBetter(w *waiter, live []*domain.Endpoint, opts placeOptions, now time.Time) *domain.Endpoint {
	better := orBetter(w.ctx)
	if better == nil || opts.arriving {
		return nil
	}
	candidates, declined, _ := a.candidatesFor(better, w, live, now)
	if !a.mayHavePlace(better, candidates) {
		return nil
	}
	blocked := opts.blocked
	opts.blocked = func(e *domain.Endpoint) bool { return blocked(e) || slices.Contains(declined, e.URLString) }
	return a.priority.withBetter(better, candidates, cmp.Or(w.home.filed, w.home.url), opts)
}
