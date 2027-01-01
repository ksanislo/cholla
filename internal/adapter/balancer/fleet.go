package balancer

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// peerReportLag covers requests on their way while a peer wrote its report. They are
	// counted twice at worst, which only makes a burst spread sooner.
	peerReportLag = 250 * time.Millisecond

	// recallRest is how long a peer that could not be asked for a request back, for example
	// because of a proxy in between, counts as one that does not know of it.
	recallRest = time.Minute

	noLimit = math.MaxInt32
)

// FleetOffer is a name requests may use and the models that answer it on each endpoint,
// by URL and most preferred first.
type FleetOffer struct {
	Candidates map[string][]string
	ID         string
	Kind       string
	// Context is how long a request for it may be.
	Context domain.PeerContext
}

// Fleet reports what a request for each offer would meet on endpoints right now. It uses
// the same view of them as Select, so an Olla ranking this one as a peer sees the choice
// this one would make.
func (p *PrioritySelector) Fleet(ctx context.Context, endpoints []*domain.Endpoint, offers []FleetOffer) domain.FleetReport {
	report := domain.FleetReport{
		Object:  "list",
		Version: domain.FleetReportVersion,
		Models:  make([]domain.FleetModel, 0, len(offers)),
	}
	l := p.loadedModels
	if l == nil {
		// Nothing reports its models, and every endpoint counts as unknown.
		l = NewLoadedModels(0, 0)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()

	overflow := l.hotOverflow
	if p.queued {
		overflow = 0
	}
	free := 0
	for _, endpoint := range endpoints {
		free = addSlots(free, p.spare(ctx, endpoint))
	}
	report.Free = reportedSlots(free)

	for _, offer := range offers {
		offerCtx := constants.WithModelChoice(ctx, domain.NewModelChoice(offer.Candidates, nil))
		model := domain.FleetModel{ID: offer.ID, Object: "model", OwnedBy: "olla", Kind: offer.Kind, Context: offer.Context.Tokens, ContextOpen: offer.Context.Open}
		served := false
		var hot, cold int // places where the model is loaded, and where it is not
		for _, endpoint := range endpoints {
			// The caller must not count on an endpoint that would refuse to load the model.
			if len(endpoint.Availability.Offered(offer.Candidates[endpoint.URLString])) == 0 {
				continue
			}
			served = true
			c := p.swapCandidate(offerCtx, l, endpoint, now)
			if c.hot && !l.loadsAlongside(c.model) && l.leaves(l.host(endpoint.URLString), endpoint, now) {
				// The other Olla would go on sending what needs no more than the default model.
				c.hot, c.occupied = false, true
			}
			l.addEndpoint(&model, c, l.host(endpoint.URLString).known(now), overflow)
			p.addOvertaking(ctx, &model, &c)
			places := noLimit
			if c.limit > 0 {
				places = int(max(0, c.limit-c.kept))
			}
			if c.hot {
				hot = addSlots(hot, places)
			} else {
				cold = addSlots(cold, places)
			}
		}
		if !served {
			continue
		}
		step, slots := walkFleet(&model, 0, false)
		model.Step, model.Free = step, reportedSlots(slots)
		model.Places = reportedSlots(cmp.Or(hot, cold))
		for _, count := range []*int{&model.Slots.Loaded, &model.Slots.Empty, &model.Slots.Overflow, &model.Slots.IdleSwap, &model.Slots.BusySwap} {
			*count = reportedSlots(*count)
		}
		report.Models = append(report.Models, model)
	}
	report.Available = len(report.Models) > 0
	return report
}

// addEndpoint adds what one endpoint could take to model's slots.
// overflow is how far a request may go over the limit of one that holds the model.
func (l *LoadedModels) addEndpoint(model *domain.FleetModel, c swapCandidate, known bool, overflow int64) {
	if known {
		loaded := c.hot || (model.Loaded != nil && *model.Loaded)
		model.Loaded = &loaded
	}
	spare := noLimit
	if c.limit > 0 {
		spare = int(c.limit - c.active - c.kept)
	}
	slots := &model.Slots
	switch {
	case c.hot:
		slots.Loaded = addSlots(slots.Loaded, spare)
		if spare < noLimit {
			slots.Overflow = addSlots(slots.Overflow, int(overflow)+min(spare, 0))
		}
	case !c.occupied:
		slots.Empty = addSlots(slots.Empty, spare)
	case !c.inUse:
		slots.IdleSwap = addSlots(slots.IdleSwap, spare)
	default:
		slots.BusySwap = addSlots(slots.BusySwap, spare)
	}
}

func (p *PrioritySelector) spare(ctx context.Context, endpoint *domain.Endpoint) int {
	limit := p.activeLimit(endpoint, "")
	if limit <= 0 {
		return noLimit
	}
	return int(limit - p.activeRequests(endpoint) - p.kept(ctx, endpoint, limit))
}

// addSlots ignores an endpoint over its limit: it takes nothing from the others.
func addSlots(total, slots int) int {
	return min(noLimit, total+max(0, slots))
}

func reportedSlots(slots int) int {
	if slots >= noLimit {
		return domain.FleetNoLimit
	}
	return slots
}

func slotsOf(reported int) int {
	if reported < 0 {
		return noLimit
	}
	return reported
}

// walkFleet returns the step the next request would land on after taken others, and the
// slots left there. A low-rank request does not go over a limit, as in rankSwapCandidates.
func walkFleet(model *domain.FleetModel, taken int, lowRank bool) (step string, slots int) {
	loaded := model.Loaded != nil && *model.Loaded
	overflow := model.Slots.Overflow
	if lowRank {
		overflow = 0
	}
	for _, s := range []struct {
		step  string
		slots int
	}{
		{domain.FleetStepLoaded, model.Slots.Loaded},
		{domain.FleetStepEmpty, model.Slots.Empty},
		{domain.FleetStepOverflow, overflow},
		{domain.FleetStepIdleSwap, model.Slots.IdleSwap},
		{domain.FleetStepShared, 0},
		{domain.FleetStepBusySwap, model.Slots.BusySwap},
	} {
		if s.step == domain.FleetStepShared {
			if loaded {
				return s.step, 0
			}
			continue
		}
		available := slotsOf(s.slots)
		if available == noLimit || taken < available {
			if available < noLimit {
				available -= taken
			}
			return s.step, available
		}
		taken -= available
	}
	return domain.FleetStepFull, 0
}

// peerState is what a peer last reported, and what it has been sent since.
type peerState struct {
	changedAt     time.Time
	noRecallUntil time.Time
	models        map[string]*domain.FleetModel
	// revision is that of the last report, and changedAt when it was first seen.
	revision string
	// sent holds when each request it may not have counted yet was sent, oldest first.
	sent []time.Time
	// free is the places that it had for us over all its hosts, or noLimit.
	free     int
	patience time.Duration
	// waits is whether requests may wait there, and patience for how long at a time.
	waits bool
	// recalls is whether it can be asked for a waiting request back, and noRecallUntil when to
	// try that again after it did not work.
	recalls bool
}

// SetFleet records a peer's report. asOf is a time at which the peer had not written it yet.
// It returns whether requests are on their way that the report may not have counted, which
// a later one would settle.
func (l *LoadedModels) SetFleet(endpointURL string, report *domain.FleetReport, asOf time.Time) (unsettled bool) {
	models := make(map[string]*domain.FleetModel, len(report.Models))
	for i := range report.Models {
		models[normaliseModelName(report.Models[i].ID)] = &report.Models[i]
	}

	if l.onFleet != nil {
		defer l.onFleet() // after the lock is free
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host := l.host(endpointURL)
	host.reportedAt = time.Now()
	if report.Revision != "" {
		host.goodUntil = host.reportedAt.Add(domain.FleetWait + loadedStateTTL)
		if report.Revision != host.peer.revision {
			host.peer.changedAt = asOf
		}
	}
	host.peer.revision = report.Revision
	host.peer.models, host.peer.free = models, slotsOf(report.Free)
	host.peer.recalls = report.Recalls
	host.peer.waits, host.peer.patience = report.Waits, cmp.Or(report.Patience, host.peer.patience, domain.PeerWaitLongest)
	if offered := host.peer.model(host.ahead.model); offered != nil {
		host.ahead.noteReport(offered.Loaded != nil && *offered.Loaded, host.reportedAt)
	}
	cutoff := asOf.Add(-peerReportLag)
	host.peer.sent = slices.DeleteFunc(host.peer.sent, cutoff.After)
	return len(host.peer.sent) > 0
}

// FleetStale ends the trust in a peer's last report that rests on being told of changes.
func (l *LoadedModels) FleetStale(endpointURL string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if host, ok := l.hosts[endpointURL]; ok {
		host.goodUntil = time.Time{}
	}
}

// peerNews returns when a peer's report last changed, zero if it does not say.
func (p *PrioritySelector) peerNews(endpointURL string) time.Time {
	l := p.loadedModels
	if l == nil {
		return time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if host, ok := l.hosts[endpointURL]; ok {
		return host.peer.changedAt
	}
	return time.Time{}
}

// lineAtPeer picks the one of peers in whose queue a request may wait that has no place
// anywhere, and how long at a time, or returns nil. before is where it has waited already
// and has its turn, and handed counts those that wait at one.
func (p *PrioritySelector) lineAtPeer(ctx context.Context, peers []*domain.Endpoint, before string, handed func(*domain.Endpoint) int64) (*domain.Endpoint, time.Duration) {
	l := p.loadedModels
	if l == nil {
		return nil, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	choice := constants.GetModelChoice(ctx)
	open := slices.DeleteFunc(slices.Clone(peers), func(e *domain.Endpoint) bool {
		host := l.host(e.URLString)
		if !host.known(now) || !host.peer.waits || p.spare(ctx, e) <= 0 {
			return true
		}
		return host.peer.model(host.peer.pick(choice, modelCandidates(ctx, e), isLowRank(ctx)).model) == nil
	})
	if len(open) == 0 {
		return nil, 0
	}
	other := func(e *domain.Endpoint) int {
		if e.URLString == before {
			return 0
		}
		return 1
	}
	chosen := slices.MinFunc(open, func(x, y *domain.Endpoint) int {
		return cmp.Or(cmp.Compare(other(x), other(y)), cmp.Compare(y.Priority, x.Priority),
			cmp.Compare(p.activeRequests(x)+handed(x), p.activeRequests(y)+handed(y)), cmp.Compare(x.Name, y.Name))
	})
	host := l.host(chosen.URLString)
	l.recordPeer(ctx, chosen, host, now)
	return chosen, host.peer.patience
}

// recallsAt reports whether the peer gives back a request that waits there when it is asked to.
func (p *PrioritySelector) recallsAt(endpointURL string) bool {
	l := p.loadedModels
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[endpointURL]
	return ok && host.peer.recalls && !time.Now().Before(host.peer.noRecallUntil)
}

// recallFailed treats the peer like one that is too old for recalls, for a while.
func (p *PrioritySelector) recallFailed(endpointURL string) {
	l := p.loadedModels
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.host(endpointURL).peer.noRecallUntil = time.Now().Add(recallRest)
}

// linePlaces is how many requests like this one could run at a peer at once. One that does
// not say counts as having the places that requests from here occupy.
func (p *PrioritySelector) linePlaces(ctx context.Context, endpoint *domain.Endpoint) int {
	places := int(p.activeRequests(endpoint))
	if l := p.loadedModels; l != nil {
		l.mu.Lock()
		host := l.host(endpoint.URLString)
		offer := host.peer.model(host.peer.pick(constants.GetModelChoice(ctx), modelCandidates(ctx, endpoint), isLowRank(ctx)).model)
		l.mu.Unlock()
		switch {
		case offer == nil || offer.Places == 0:
		case offer.Places < 0:
			places = noLimit
		default:
			places = offer.Places
		}
	}
	if limit := p.activeLimit(endpoint, ""); limit > 0 {
		places = min(places, int(limit))
	}
	return max(1, places)
}

// reportsFull reports whether a peer has no free place for any model by its last report. It may
// still let a request overtake or wait.
func (p *PrioritySelector) reportsFull(peer *domain.Endpoint) bool {
	l := p.loadedModels
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host, ok := l.hosts[peer.URLString]
	if !ok || !host.known(time.Now()) {
		return false
	}
	for _, model := range host.peer.models {
		slots := &model.Slots
		if most := max(slotsOf(slots.Loaded), slotsOf(slots.Empty), slotsOf(slots.IdleSwap), slotsOf(slots.BusySwap)); most > 0 {
			return false
		}
	}
	return true
}

// PeerFree returns the places that a peer last reported free for us, without those taken
// since. ok is false if it has not said lately, or has no limit.
func (p *PrioritySelector) PeerFree(endpoint *domain.Endpoint) (free int, ok bool) {
	l := p.loadedModels
	if l == nil {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host, found := l.hosts[endpoint.URLString]
	if !found || !host.known(time.Now()) || host.peer.free >= noLimit {
		return 0, false
	}
	return max(0, host.peer.free-len(host.peer.sent)), true
}

// RoomFor returns what is known of the places for model on endpoint, for display.
func (p *PrioritySelector) RoomFor(endpoint *domain.Endpoint, model string) domain.ModelRoom {
	if !endpoint.Peer {
		limit := p.activeLimit(endpoint, model)
		if limit <= 0 {
			return domain.ModelRoom{}
		}
		return domain.ModelRoom{Free: new(max(0, limit-p.activeRequests(endpoint)))}
	}
	l := p.loadedModels
	if l == nil {
		return domain.ModelRoom{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	host, found := l.hosts[endpoint.URLString]
	if !found || !host.known(time.Now()) {
		return domain.ModelRoom{}
	}
	offer := host.peer.model(model)
	if offer == nil {
		return domain.ModelRoom{}
	}
	room := domain.ModelRoom{Loaded: offer.Loaded}
	if slots := offer.Slots.Loaded; slots >= 0 {
		room.Free = new(int64(max(0, slots-len(host.peer.sent))))
	}
	return room
}

// finished notes that a request to a peer ended, which frees a slot there whether or not
// the last report counted it.
func (l *LoadedModels) finished(endpointURL string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if host, ok := l.hosts[endpointURL]; ok && len(host.peer.sent) > 0 {
		host.peer.sent = slices.Delete(host.peer.sent, 0, 1)
	}
}

func (s *peerState) model(name string) *domain.FleetModel {
	name = normaliseModelName(name)
	if model, ok := s.models[name]; ok {
		return model
	}
	if !strings.Contains(name, ":") {
		// Ollama models may be asked for without their default tag.
		return s.models[name+":latest"]
	}
	return nil
}

var fleetSteps = []string{
	domain.FleetStepLoaded, domain.FleetStepEmpty, domain.FleetStepOverflow, domain.FleetStepIdleSwap,
	domain.FleetStepShared, domain.FleetStepBusySwap, domain.FleetStepFull,
}

// peerOffer is what a peer can do for a request.
type peerOffer struct {
	model string
	step  string
	slots int
	cost  int
}

// pick returns the candidate the peer can serve at the cheapest step, with that step. A
// peer is many hosts, so unlike on one host the first loaded candidate is not always the
// best: another may be loaded where there is still a free slot. The model is empty when the
// peer would have to load one that the request must not load.
func (s *peerState) pick(choice *domain.ModelChoice, candidates []string, lowRank bool) peerOffer {
	picked := peerOffer{step: domain.FleetStepFull}
	if choice.Levels() == nil {
		picked.model = candidates[0]
	}
	best := len(fleetSteps)
	for _, name := range candidates {
		offered := s.model(name)
		if offered == nil {
			continue
		}
		step, slots := walkFleet(offered, len(s.sent), lowRank)
		var own int
		if choice.Levels() != nil {
			loaded := step == domain.FleetStepLoaded || step == domain.FleetStepOverflow || step == domain.FleetStepShared
			if !loaded && !choice.Loadable(name) {
				continue
			}
			own = choice.Cost(name)
		}
		if at := slices.Index(fleetSteps, step); at < best || (at == best && own < picked.cost) {
			best, picked = at, peerOffer{model: name, step: step, slots: slots, cost: own}
		}
	}
	return picked
}

// peerFill is how much of a peer is in use for us: of the places where ours run and those it
// has free. spare is what our own limit for it leaves.
func peerFill(active, spare int64, step string, slots int) fill {
	free := int64(0)
	if step == domain.FleetStepLoaded {
		free = max(0, min(spare, int64(slots)))
	}
	switch {
	case free >= noLimit:
		return fill{unlimited: true}
	case active+free == 0:
		return fill{used: 1, places: 1} // others have all of it
	}
	return fill{used: active, places: active + free}
}

// peerCandidate describes a peer to the ranking as the one host the request would get
// there. Its own limit here still applies on top of what it reports.
func (s *peerState) candidate(c swapCandidate, choice *domain.ModelChoice, candidates []string, hotOverflow int64, lowRank bool) swapCandidate {
	offer := s.pick(choice, candidates, lowRank)
	step, slots := offer.step, offer.slots
	c.model, c.cost, c.unfit = offer.model, offer.cost, choice.Levels() != nil && offer.model == ""
	spare := int64(noLimit)
	if c.limit > 0 {
		spare = c.limit - c.active - c.kept
	}
	c.holds = c.model != "" && slices.ContainsFunc(candidates, func(name string) bool {
		offered := s.model(name)
		return offered != nil && offered.Loaded != nil && *offered.Loaded
	})
	c.fill = peerFill(c.active, spare, step, slots)
	switch step {
	case domain.FleetStepLoaded:
		c.hot = true
		spare = min(spare, int64(slots))
	case domain.FleetStepEmpty:
		spare = min(spare, int64(slots))
	case domain.FleetStepOverflow:
		c.hot = true
		spare = min(spare, 0)
	case domain.FleetStepShared:
		c.hot = true
		spare = min(spare, -hotOverflow)
	case domain.FleetStepIdleSwap:
		c.occupied = true
		spare = min(spare, int64(slots))
	case domain.FleetStepBusySwap:
		c.occupied, c.inUse = true, true
		spare = min(spare, int64(slots))
	default:
		c.occupied, c.inUse = true, true
		spare = min(spare, 0)
	}
	c.limit, c.active, c.kept = 1, 1-spare, 0
	c.busy = c.inUse
	return c
}
