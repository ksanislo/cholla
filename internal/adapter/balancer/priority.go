package balancer

import (
	"context"
	"errors"
	"math/rand"
	"slices"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// PrioritySelector implements priority-based endpoint selection with connection tracking
type PrioritySelector struct {
	statsCollector ports.StatsCollector
	logger         logger.StyledLogger // nil logs nothing
	loadedModels   *LoadedModels
	// occupancy changes with every request that begins or ends.
	occupancy signal
	// ranks is what the running requests may be displaced by.
	ranks         runningRanks
	busyThreshold int64
	// reservedAbove is the rank above which a request may use reserved slots.
	reservedAbove int
	// soonest says how soon each host would give the first token; nil knows nothing of it.
	soonest Soonest
	// queued is set when requests wait instead of going over an endpoint's limit.
	queued bool
}

// PriorityOption configures opt-in priority routing behaviour.
type PriorityOption func(*PrioritySelector)

// WithPriorityBusyThreshold skips endpoints with this many active connections.
// Zero preserves strict priority selection.
func WithPriorityBusyThreshold(threshold int) PriorityOption {
	return func(p *PrioritySelector) { p.busyThreshold = int64(threshold) }
}

// WithLoadedModels makes selection avoid evicting models that are in use.
func WithLoadedModels(models *LoadedModels) PriorityOption {
	return func(p *PrioritySelector) { p.loadedModels = models }
}

// WithReservedSlots keeps each endpoint's reserved slots for requests above rank.
func WithReservedSlots(rank int) PriorityOption {
	return func(p *PrioritySelector) { p.reservedAbove = rank }
}

// WithLogger logs why an endpoint is made to replace a loaded model.
func WithLogger(log logger.StyledLogger) PriorityOption {
	return func(p *PrioritySelector) { p.logger = log }
}

// WithQueue tells the selector that an Admission in front of it holds requests back.
func WithQueue() PriorityOption {
	return func(p *PrioritySelector) { p.queued = true }
}

// NewPrioritySelector creates a new priority-based endpoint selector
func NewPrioritySelector(statsCollector ports.StatsCollector, options ...PriorityOption) *PrioritySelector {
	p := &PrioritySelector{statsCollector: statsCollector, reservedAbove: -1}
	for _, option := range options {
		option(p)
	}
	return p
}

// Name returns the name of the selection strategy
func (p *PrioritySelector) Name() string {
	return DefaultBalancerPriority
}

// Select chooses the highest priority routable endpoint with weighted selection for non-healthy statuses
func (p *PrioritySelector) Select(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("no endpoints available")
	}

	// Filter only routable endpoints
	routable := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.Status.IsRoutable() {
			routable = append(routable, endpoint)
		}
	}

	if len(routable) == 0 {
		return nil, errors.New("no routable endpoints available")
	}

	ctx = namedFirst(ctx)
	if better := orBetter(ctx); better != nil {
		return p.selectNamed(ctx, better, routable)
	}
	return p.selectAmong(ctx, routable)
}

func (p *PrioritySelector) selectAmong(ctx context.Context, routable []*domain.Endpoint) (*domain.Endpoint, error) {
	if endpoint, err := p.selectAvoidingSwaps(ctx, routable); endpoint != nil || err != nil {
		return endpoint, err
	}
	return p.selectByPriority(p.belowCapacity(ctx, routable), wantedModel(ctx), p.wantedFill(ctx)), nil
}

// activeLimit returns the in-flight count at which endpoint counts as busy for requests
// for model, which may be empty. Zero means it never does.
func (p *PrioritySelector) activeLimit(endpoint *domain.Endpoint, model string) int64 {
	return endpoint.Availability.Limit(p.configuredLimit(endpoint), model)
}

func (p *PrioritySelector) configuredLimit(endpoint *domain.Endpoint) int64 {
	if endpoint.MaxActive > 0 {
		return int64(endpoint.MaxActive)
	}
	return p.busyThreshold
}

// surelyFull reports whether endpoint has no free place for any request, whatever it asks
// for. A peer may also be so by its own report, which only counts for requests that weighsModels
// is true for.
func (p *PrioritySelector) surelyFull(endpoint *domain.Endpoint) bool {
	most := endpoint.Availability.MostPlaces(p.configuredLimit(endpoint))
	return most > 0 && p.activeRequests(endpoint) >= most || endpoint.Peer && p.reportsFull(endpoint)
}

// activeRequests counts what endpoint is running: this Olla's own requests, and those that
// the endpoint reports from elsewhere.
func (p *PrioritySelector) activeRequests(endpoint *domain.Endpoint) int64 {
	return p.statsCollector.GetConnectionCount(endpoint.URLString) + endpoint.Availability.Others()
}

// kept is how many of endpoint's places are not for this request. One is always left: a
// host may turn out to have fewer places than are to be kept.
func (p *PrioritySelector) kept(ctx context.Context, endpoint *domain.Endpoint, limit int64) int64 {
	if endpoint.ReservedSlots <= 0 {
		return 0
	}
	if rank, ok := constants.GetRequestRank(ctx); !ok || rank.Rank > p.reservedAbove {
		return 0
	}
	return min(int64(endpoint.ReservedSlots), max(0, limit-1))
}

// hasRoom reports whether endpoint has a place for this request.
func (p *PrioritySelector) hasRoom(ctx context.Context, endpoint *domain.Endpoint) bool {
	limit := p.activeLimit(endpoint, requestedModel(ctx, endpoint))
	return limit <= 0 || p.activeRequests(endpoint)+p.kept(ctx, endpoint, limit) < limit
}

// belowCapacity keeps strict priority among candidates below their busy
// threshold. If every endpoint is busy it returns them all, preserving the usual
// priority fallback rather than turning a routing preference into an admission limit.
// Low-rank requests then get the lowest-priority endpoints instead, which leaves the
// better ones to requests that matter more.
func (p *PrioritySelector) belowCapacity(ctx context.Context, routable []*domain.Endpoint) []*domain.Endpoint {
	available := make([]*domain.Endpoint, 0, len(routable))
	for _, endpoint := range routable {
		if p.hasRoom(ctx, endpoint) {
			available = append(available, endpoint)
		}
	}
	if available = p.withoutHeldBack(ctx, available, routable); len(available) > 0 {
		return available
	}
	if isLowRank(ctx) {
		return lowestPriority(routable)
	}
	return routable
}

// isLowRank reports whether the request is in the low band. High and normal requests
// are routed alike, as is everything when rank routing is off.
func isLowRank(ctx context.Context) bool {
	rank, _ := constants.GetRequestRank(ctx)
	return rank.Band == domain.RankBandLow
}

// lowestPriority returns the endpoints sharing the lowest priority.
func lowestPriority(endpoints []*domain.Endpoint) []*domain.Endpoint {
	var lowest []*domain.Endpoint
	for _, endpoint := range endpoints {
		if len(lowest) > 0 && endpoint.Priority > lowest[0].Priority {
			continue
		}
		if len(lowest) > 0 && endpoint.Priority < lowest[0].Priority {
			lowest = lowest[:0]
		}
		lowest = append(lowest, endpoint)
	}
	return lowest
}

// selectByPriority picks from the highest-priority tier of a non-empty candidate
// list, there the endpoint with the smallest share of its places in use. model names what
// each would be asked for, and fillOf how full it is for this request. It reorders the slice
// it is given.
func (p *PrioritySelector) selectByPriority(routable []*domain.Endpoint, model func(*domain.Endpoint) string, fillOf func(*domain.Endpoint) fill) *domain.Endpoint {
	// Sort by priority (highest first). Unstable on purpose: an endpoint's
	// position inside a tied tier does not change its share, because the
	// weighted selection below gives every endpoint weight/total whatever
	// the order, so a stable sort would only cost more.
	slices.SortFunc(routable, func(a, b *domain.Endpoint) int {
		switch {
		case a.Priority > b.Priority:
			return -1
		case a.Priority < b.Priority:
			return 1
		}
		return 0
	})

	if anyJoins(routable) {
		return p.selectJoined(routable, model, fillOf)
	}

	// Get the highest priority tier
	highestPriority := routable[0].Priority
	// Pre-allocate with capacity for all routable endpoints (worst case all have same priority)
	highestPriorityEndpoints := make([]*domain.Endpoint, 0, len(routable))

	for _, endpoint := range routable {
		if endpoint.Priority == highestPriority {
			highestPriorityEndpoints = append(highestPriorityEndpoints, endpoint)
		} else {
			break // Since sorted, we can break early
		}
	}

	// If only one endpoint at highest priority, return it
	if len(highestPriorityEndpoints) == 1 {
		return highestPriorityEndpoints[0]
	}

	// Multiple endpoints at same priority - use weighted selection
	return p.weightedSelect(p.leastBusy(highestPriorityEndpoints, model))
}

// leastBusy keeps the endpoints with the smallest share of their places in use, those of
// others included. It keeps all when the limit of one is not known, since nothing can then
// be said about how they compare.
func (p *PrioritySelector) leastBusy(endpoints []*domain.Endpoint, model func(*domain.Endpoint) string) []*domain.Endpoint {
	var least []*domain.Endpoint
	var active, limit int64 // of those kept
	for _, endpoint := range endpoints {
		ownLimit := p.activeLimit(endpoint, model(endpoint))
		if ownLimit <= 0 {
			return endpoints
		}
		own := p.activeRequests(endpoint)
		// Compares own/ownLimit with active/limit without rounding.
		diff := own*limit - active*ownLimit
		// At an equal share the smaller one goes first, so that it has its second chat when the
		// larger is half full. Idle ones stay equal, or the smaller would get every single chat.
		if len(least) == 0 || diff < 0 || diff == 0 && active > 0 && ownLimit < limit {
			least, active, limit = least[:0], own, ownLimit
			diff = 0
		}
		if diff == 0 && (active == 0 || ownLimit == limit) {
			least = append(least, endpoint)
		}
	}
	return least
}

// wantedModel is what each endpoint would be asked for when nothing is known about what is
// loaded.
func wantedModel(ctx context.Context) func(*domain.Endpoint) string {
	return func(endpoint *domain.Endpoint) string { return requestedModel(ctx, endpoint) }
}

// weightedSelect performs weighted selection based on endpoint status
func (p *PrioritySelector) weightedSelect(endpoints []*domain.Endpoint) *domain.Endpoint {
	if len(endpoints) == 1 {
		return endpoints[0]
	}

	// Calculate total weight
	totalWeight := 0.0
	for _, endpoint := range endpoints {
		totalWeight += endpoint.Status.GetTrafficWeight()
	}

	// All endpoints have 0 weight, fallback to random selection
	if totalWeight == 0 {
		//nolint:gosec // fallback to non-secure random is fine here for endpoint shuffling
		return endpoints[rand.Intn(len(endpoints))]
	}

	// Weighted random selection
	//nolint:gosec // pseudo-random is okay for load balancing
	r := rand.Float64() * totalWeight
	weightSum := 0.0

	for _, endpoint := range endpoints {
		weightSum += endpoint.Status.GetTrafficWeight()
		if r <= weightSum {
			return endpoint
		}
	}

	// Fallback (shouldn't reach here)
	return endpoints[len(endpoints)-1]
}

// IncrementConnections increments the connection count for an endpoint
func (p *PrioritySelector) IncrementConnections(endpoint *domain.Endpoint) {
	p.statsCollector.RecordConnection(endpoint, 1)
	p.occupancy.notify()
}

// OccupancyChange returns a channel that is closed when the next request begins or ends.
func (p *PrioritySelector) OccupancyChange() <-chan struct{} { return p.occupancy.next() }

// DecrementConnections decrements the connection count for an endpoint
func (p *PrioritySelector) DecrementConnections(endpoint *domain.Endpoint) {
	p.statsCollector.RecordConnection(endpoint, -1)
	defer p.occupancy.notify()
	switch {
	case p.loadedModels == nil:
	case endpoint.Peer:
		p.loadedModels.finished(endpoint.URLString)
	default:
		p.loadedModels.noteEnd(endpoint.URLString)
	}
}
