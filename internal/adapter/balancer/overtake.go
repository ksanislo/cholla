package balancer

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// rankCounts is how many requests run with each rank, as backends are told it.
type rankCounts struct {
	streamed domain.RankCounts
	whole    domain.RankCounts // answered in one piece, which must not be paused
}

// below returns how many can be paused for a request of rank. A backend begins with the
// lowest, so none from the lowest rank up that must not be paused.
func (c *rankCounts) below(rank int) int64 {
	var n int
	for _, count := range c.streamed[:min(max(rank, 0), c.whole.Lowest())] {
		n += count
	}
	return int64(n)
}

// lowest returns the lowest rank that is running.
func (c *rankCounts) lowest() int { return min(c.streamed.Lowest(), c.whole.Lowest()) }

// runningRanks counts this Olla's own running requests by endpoint URL and rank.
type runningRanks struct {
	byURL map[string]*rankCounts
	mu    sync.Mutex
}

func (r *runningRanks) add(url string, rank int, whole bool, change int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts, ok := r.byURL[url]
	if !ok {
		if r.byURL == nil {
			r.byURL = make(map[string]*rankCounts)
		}
		counts = &rankCounts{}
		r.byURL[url] = counts
	}
	of := &counts.streamed
	if whole {
		of = &counts.whole
	}
	of[min(max(rank, 0), domain.MaxRank)] += change
}

func (r *runningRanks) on(url string) rankCounts {
	r.mu.Lock()
	defer r.mu.Unlock()
	if counts, ok := r.byURL[url]; ok {
		return *counts
	}
	return rankCounts{}
}

// runningOn returns the ranks of all requests on a host, as far as they are known: ours, which
// count from the moment they are sent there, and those of others that it last reported.
func (p *PrioritySelector) runningOn(endpoint *domain.Endpoint) rankCounts {
	running := p.ranks.on(endpoint.URLString)
	if !endpoint.Availability.RanksRunning() {
		return running
	}
	streamed, whole := endpoint.Availability.OtherRanks()
	for rank := range streamed {
		running.streamed[rank] += streamed[rank]
		running.whole[rank] += whole[rank]
	}
	return running
}

// sentRank is the rank that a request has for a backend that does not limit it.
func sentRank(ctx context.Context) int {
	if rank, _ := constants.GetRequestRank(ctx); rank.Claimed {
		return rank.Sent()
	}
	return defaultQueueRank // it is not told one, and this is what it assumes
}

// rankAt is the rank that endpoint goes by for the request.
func rankAt(ctx context.Context, endpoint *domain.Endpoint) int {
	return rankThere(ctx, endpoint, sentRank(ctx))
}

// rankThere is what endpoint makes of rank: a header in the config comes before it, and the key
// that the request carries may be limited to less.
func rankThere(ctx context.Context, endpoint *domain.Endpoint, rank int) int {
	if fixed, ok := constants.FixedRank(ctx, endpoint); ok {
		rank = fixed
	}
	return min(rank, endpoint.RankLimit(domain.ClientFrom(ctx)))
}

// displaceable returns how many of the running requests on endpoint would make way for one
// of rank. A backend that applies ranks to running answers pauses the lowest ones when all
// its places are taken. An older Saguaro only knows that an urgent request goes before the
// others.
func displaceable(endpoint *domain.Endpoint, running *rankCounts, rank int) int64 {
	switch {
	case endpoint.Availability.RanksRunning():
		return running.below(rank)
	case endpoint.Type == domain.ProfileSaguaro && rank >= domain.UrgentRank:
		return running.below(domain.UrgentRank)
	}
	return 0
}

// beyond returns how many more requests of rank an endpoint takes although active of limit
// places are in use. Each one over the limit needs a running request that makes way, and the
// lowest have done so already for those that are over it now. In other words, at most limit
// requests of this rank or a higher one are there at once. One whose rank is not known is
// never expected to make way.
//
// While a backend has a place left, which the limit may keep free, it would pause nobody and
// run one more, so the limit is kept then.
func beyond(endpoint *domain.Endpoint, running *rankCounts, rank int, active, limit int64) int64 {
	if limit <= 0 || active < limit {
		return 0 // there is a place, or one that is kept from this request
	}
	if all := endpoint.Availability.AllSlots(); all == 0 || active < all {
		return 0
	}
	return max(0, displaceable(endpoint, running, rank)-(active-limit))
}

// overtaking is an endpoint that a request can go to although it is full.
type overtaking struct {
	c swapCandidate
	// lowest is the rank of the least important request there.
	lowest int
}

// overtake picks the endpoint where a request makes the least important one pause, among
// those that have a suitable model loaded, or nil if there is none. The request that has to
// wait keeps its connection and goes on later. With look nothing is noted.
func (p *PrioritySelector) overtake(ctx context.Context, endpoints []*domain.Endpoint, blocked func(*domain.Endpoint) bool, look bool) *domain.Endpoint {
	if len(endpoints) == 0 || !p.weighsModels(ctx, endpoints) {
		return nil
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	var found []overtaking
	for _, endpoint := range endpoints {
		if blocked(endpoint) {
			continue
		}
		if o, ok := p.overtakingOn(ctx, l, endpoint, rankAt(ctx, endpoint), now); ok {
			found = append(found, o)
		}
	}
	if len(found) == 0 {
		return nil
	}
	lowest := slices.MinFunc(found, func(x, y overtaking) int { return x.lowest - y.lowest }).lowest
	var candidates []swapCandidate
	var picked []*domain.Endpoint
	for _, o := range found {
		if o.lowest == lowest {
			candidates, picked = append(candidates, o.c), append(picked, o.c.endpoint)
		}
	}
	chosen := p.selectByPriority(picked, chosenModel(candidates), candidateFill(candidates))
	if !look {
		p.goAhead(ctx, candidates, chosen, lowest, now)
	}
	return chosen
}

// goAhead notes that a request is on its way to chosen, although that is full. The caller
// holds the lock of the loaded models.
func (p *PrioritySelector) goAhead(ctx context.Context, candidates []swapCandidate, chosen *domain.Endpoint, lowest int, now time.Time) {
	p.commit(ctx, candidates, chosen, now)
	domain.RequestProgressFrom(ctx).GoAhead()
	if choice := constants.GetModelChoice(ctx); choice != nil && chosen.Peer {
		// commit goes by where a place is free.
		choice.Pick(chosen.URLString, chosenModel(candidates)(chosen))
	}
	if p.logger != nil {
		p.logger.Info("Request goes ahead of a running one on a full endpoint", "endpoint", chosen.Name, "rank", rankAt(ctx, chosen), "lowest_running", lowest)
	}
}

// overtakePreferred is overtake for an urgent request whose task lists hosts to use first, and
// is asked before a free place is looked for. It returns the first host on the list that the
// request can go ahead on, or nil once an earlier one has a free place, or if there is none.
//
// Somebody waits for an urgent answer, and the list says where it comes soonest. A less
// important one that pauses meanwhile loses only time. For ranks below that it would be a bad
// trade: with a free place elsewhere both could be answered.
//
// blocked is what keeps the request from a free place, and behind from going ahead.
func (p *PrioritySelector) overtakePreferred(ctx context.Context, endpoints []*domain.Endpoint, blocked, behind func(*domain.Endpoint) bool, look bool) *domain.Endpoint {
	hosts := domain.RequestTaskFrom(ctx).PreferHosts
	if len(hosts) == 0 || sentRank(ctx) < domain.UrgentRank || len(endpoints) == 0 || !p.weighsModels(ctx, endpoints) {
		return nil
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	candidates := make([]swapCandidate, len(endpoints))
	best := math.MaxInt // the cost of the best suited model that has a free place
	for i, endpoint := range endpoints {
		candidates[i] = p.swapCandidate(ctx, l, endpoint, now)
		c := &candidates[i]
		c.blocked = blocked(endpoint)
		if c.hot && c.under(0) {
			best = min(best, c.cost)
		}
	}
	for _, host := range hosts {
		i := slices.IndexFunc(endpoints, func(e *domain.Endpoint) bool { return strings.EqualFold(e.Name, host) })
		if i < 0 {
			continue
		}
		c := &candidates[i]
		if c.hot && c.under(0) {
			return nil
		}
		// A model that is only expected there may take minutes to load.
		if behind(c.endpoint) || (!c.endpoint.Peer && !c.reported) {
			continue
		}
		o, ok := p.overtakingOn(ctx, l, c.endpoint, rankAt(ctx, c.endpoint), now)
		if !ok || o.c.cost > best {
			continue // the list decides among models that suit as well, no more
		}
		if !look {
			p.goAhead(ctx, []swapCandidate{o.c}, c.endpoint, o.lowest, now)
		}
		return c.endpoint
	}
	return nil
}

// holders returns the endpoints that a request can wait for: those with a suitable model
// loaded, or all if none has one.
func (p *PrioritySelector) holders(ctx context.Context, endpoints []*domain.Endpoint) []*domain.Endpoint {
	if len(endpoints) == 0 || !p.weighsModels(ctx, endpoints) {
		return endpoints
	}
	l := p.loadedModels
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	hot := slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool {
		c := p.swapCandidate(ctx, l, e, now)
		return !c.hot
	})
	if len(hot) == 0 {
		return endpoints
	}
	return hot
}

func (p *PrioritySelector) overtakingOn(ctx context.Context, l *LoadedModels, endpoint *domain.Endpoint, rank int, now time.Time) (o overtaking, ok bool) {
	if endpoint.Peer {
		return p.overtakingAtPeer(ctx, l, endpoint, rank, now)
	}
	c := p.swapCandidate(ctx, l, endpoint, now)
	if !c.hot || c.unfit {
		return o, false
	}
	running := p.runningOn(endpoint)
	if beyond(endpoint, &running, rank, c.active, c.limit) == 0 {
		return o, false
	}
	return overtaking{c: c, lowest: running.lowest()}, true
}

// overtakingAtPeer goes by what the peer says about its hosts. This Olla's own limit for the
// peer applies like that of a host.
func (p *PrioritySelector) overtakingAtPeer(ctx context.Context, l *LoadedModels, endpoint *domain.Endpoint, rank int, now time.Time) (o overtaking, ok bool) {
	host := l.host(endpoint.URLString)
	if !host.known(now) {
		return o, false
	}
	if limit := p.activeLimit(endpoint, ""); limit > 0 {
		running := p.ranks.on(endpoint.URLString)
		if over := p.activeRequests(endpoint) + 1 - limit; over > 0 && over > running.below(rank) {
			return o, false
		}
	}
	choice := constants.GetModelChoice(ctx)
	for _, name := range modelCandidates(ctx, endpoint) {
		offered := host.peer.model(name)
		if offered == nil || rank >= len(offered.Overtake) || offered.Overtake[rank] <= len(host.peer.sent) {
			continue
		}
		var cost int
		if choice.Levels() != nil {
			cost = choice.Cost(name)
		}
		if ok && cost >= o.c.cost {
			continue
		}
		o.c = swapCandidate{endpoint: endpoint, model: name, cost: cost, hot: true}
		// The lowest rank with a place there is one above what is running.
		o.lowest = slices.IndexFunc(offered.Overtake, func(n int) bool { return n > 0 }) - 1
		ok = true
	}
	return o, ok
}

// addOvertaking adds the places that a request of each rank could get on a full endpoint,
// if the caller may claim that rank.
func (p *PrioritySelector) addOvertaking(ctx context.Context, model *domain.FleetModel, c *swapCandidate) {
	if !c.hot {
		return
	}
	for rank, more := range p.overtakers(ctx, c.endpoint, c.active, c.limit) {
		if model.Overtake == nil {
			model.Overtake = make([]int, domain.MaxRank+1)
		}
		model.Overtake[rank] += more
	}
}

// overtakers returns how many more requests of each rank a full endpoint takes from the caller,
// or nil if none.
func (p *PrioritySelector) overtakers(ctx context.Context, endpoint *domain.Endpoint, active, limit int64) (byRank []int) {
	if !p.queued {
		return nil
	}
	highest := domain.MaxRank
	if client := domain.ClientFrom(ctx); client != nil && client.MaxRank != nil {
		highest = *client.MaxRank
	}
	running := p.runningOn(endpoint)
	for rank := range domain.MaxRank + 1 {
		more := beyond(endpoint, &running, rankThere(ctx, endpoint, max(domain.MinSentRank, min(rank, highest))), active, limit)
		if more == 0 {
			continue
		}
		if byRank == nil {
			byRank = make([]int, domain.MaxRank+1)
		}
		byRank[rank] = int(more)
	}
	return byRank
}
