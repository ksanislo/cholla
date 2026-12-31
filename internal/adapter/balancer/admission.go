package balancer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

const (
	// admissionTick is how often waiting requests look at what changed without a request
	// ending here: a backend's report, a hold, an endpoint's health.
	admissionTick = 250 * time.Millisecond

	// busyModelPatience is how long a request waits before it makes an endpoint replace a
	// model that is running requests. Two models that share one endpoint would otherwise
	// take turns with every request.
	busyModelPatience = 30 * time.Second

	// limitRetryAfter is for a client over its own limit when nothing waits here, and
	// peerRetryAfter for another Olla, which does the waiting for its clients.
	limitRetryAfter = 5 * time.Second
	peerRetryAfter  = 2 * time.Second

	// lateEntryAge is how long after a request ran out of time its next try is recognised.
	lateEntryAge = 10 * time.Minute

	// A conversation waits for its own host about as long as another one would take to read
	// it again. assumedReadSpeed is in tokens per second, for hosts that do not say, and
	// bytesPerToken is for requests whose tokens nobody has counted.
	assumedReadSpeed = 1500
	bytesPerToken    = 4
	minPinPatience   = 5 * time.Second

	defaultQueueRank = 5

	shuttingDown = "shutting down, try again"
)

// Admission decides when a request may start. It applies the clients' limits and, with the
// queue enabled, keeps requests here until an endpoint has a free place for them.
//
// Finding a place and taking it happen under one lock, so a place is never given twice and
// no request can slip past one that has been waiting longer for the same place.
type Admission struct {
	domain.EndpointSelector // the selector behind it, for everything else

	priority *PrioritySelector     // only with the queue
	sticky   *StickySessionWrapper // nil without sticky sessions
	// live lists the endpoints that take requests right now, for any client.
	live   func() []*domain.Endpoint
	logger logger.StyledLogger
	// kick wakes the dispatcher when a place was given back.
	kick    chan struct{}
	clients map[string]*clientLoad
	// contexts holds the running requests of each endpoint, by URL, whose length is known.
	contexts map[string]map[*contextPlace]struct{}
	// waitedFor holds, by URL, the endpoints where a request waits that has its turn before
	// the one being dispatched, and the highest rank that one of them came with.
	waitedFor map[string]int
	// late remembers when requests that ran out of time first arrived.
	late        map[string]time.Time
	since       time.Time // when the clients' notStarted began
	waiting     []*waiter // by number
	cfg         config.QueueConfig
	queuedBytes int64
	lastNumber  uint64
	mu          sync.Mutex
	dispatching bool
	closed      bool
}

type clientLoad struct {
	// limits is the client as last seen; nil without client keys.
	limits  *domain.Client
	running map[string]int // by endpoint name
	total   int
	waiting int
	// notStarted counts since the start.
	notStarted domain.NotStarted
}

// contextPlace is the part of an endpoint's context memory that one request takes.
type contextPlace struct {
	since  time.Time
	tokens int64
}

// waiter is a request without a place. Everything in it belongs to Admission's lock.
type waiter struct {
	ctx       context.Context
	since     time.Time
	ticket    *domain.Ticket
	client    *domain.Client
	load      *clientLoad
	endpoints map[string]*domain.Endpoint // that may serve it, by URL, as of its arrival
	done      chan struct{}               // closed once place or err is set
	place     *domain.Place
	err       error
	// home is where its conversation is, if that is known.
	home chatHome
	rank int
	// anywhere lets a pinned conversation leave its endpoint.
	anywhere bool
}

// NewAdmission puts an Admission in front of selector. With the queue enabled, priority is
// the balancer at its core and live lists the endpoints that take requests; sticky is nil
// without sticky sessions.
func NewAdmission(selector domain.EndpointSelector, priority *PrioritySelector, sticky *StickySessionWrapper,
	cfg config.QueueConfig, live func() []*domain.Endpoint, log logger.StyledLogger,
) *Admission {
	a := &Admission{
		EndpointSelector: selector,
		priority:         priority,
		sticky:           sticky,
		cfg:              cfg,
		live:             live,
		logger:           log,
		kick:             make(chan struct{}, 1),
		clients:          make(map[string]*clientLoad),
		contexts:         make(map[string]map[*contextPlace]struct{}),
		late:             make(map[string]time.Time),
		since:            time.Now(),
	}
	if priority != nil && priority.loadedModels != nil {
		priority.loadedModels.onFleet = a.wake
	}
	return a
}

// declined reports whether endpoint turned w away and is not to be asked again yet. A peer
// may be as soon as it reports something new.
func (a *Admission) declined(w *waiter, endpoint *domain.Endpoint, now time.Time) bool {
	if !w.ticket.Declined(endpoint.URLString, now) {
		return false
	}
	return !endpoint.Peer || !a.priority.peerNews(endpoint.URLString).After(w.ticket.DeclinedAt(endpoint.URLString))
}

// Queues reports whether requests wait here.
func (a *Admission) Queues() bool { return a.cfg.Enabled }

// DecrementConnections also tells waiting requests, for one that never needed a place.
func (a *Admission) DecrementConnections(endpoint *domain.Endpoint) {
	a.EndpointSelector.DecrementConnections(endpoint)
	a.wake()
}

func (a *Admission) wake() {
	select {
	case a.kick <- struct{}{}:
	default: // a wake-up is already on its way
	}
}

func (a *Admission) load(client *domain.Client) *clientLoad {
	var name string
	if client != nil {
		name = client.Name
	}
	load, ok := a.clients[name]
	if !ok {
		load = &clientLoad{running: make(map[string]int)}
		a.clients[name] = load
	}
	load.limits = client
	return load
}

// full reports whether the client has all the requests running that it may.
func (c *clientLoad) full() bool {
	return c.limits != nil && c.limits.MaxConcurrent > 0 && c.total >= c.limits.MaxConcurrent
}

func (c *clientLoad) fullOn(endpoint *domain.Endpoint) bool {
	if c.limits == nil {
		return false
	}
	limit := c.limits.Keychain[endpoint.Name].MaxConcurrent
	return limit > 0 && c.running[endpoint.Name] >= limit
}

// contextFits reports whether endpoint has the memory left for a request of so many tokens.
// It says yes when that is not known, and always on one that is running nothing: whether a
// request fits at all is not decided here. The caller holds the lock.
func (a *Admission) contextFits(endpoint *domain.Endpoint, tokens int64) bool {
	use := endpoint.Availability.ContextUse()
	if use == nil || tokens <= 0 {
		return true
	}
	var own, unseen int64
	for place := range a.contexts[endpoint.URLString] {
		own += place.tokens
		if !place.since.Before(use.AsOf) {
			unseen += place.tokens
		}
	}
	// A long prompt that is still being read may count for little in the report.
	taken := max(own, use.Active+unseen)
	return taken == 0 || taken+tokens <= use.Total
}

// occupy counts a request on endpoint until its place is released, and notes then that its
// conversation's turn has ended. The caller holds the lock.
func (a *Admission) occupy(load *clientLoad, endpoint *domain.Endpoint, ticket *domain.Ticket, rank int, turn *turnEnd) *domain.Place {
	tokens, whole := ticket.Tokens, ticket.Whole
	a.IncrementConnections(endpoint)
	if a.priority != nil {
		a.priority.ranks.add(endpoint.URLString, rank, whole, 1)
	}
	part := &contextPlace{since: time.Now(), tokens: tokens}
	if tokens > 0 {
		if a.contexts[endpoint.URLString] == nil {
			a.contexts[endpoint.URLString] = make(map[*contextPlace]struct{})
		}
		a.contexts[endpoint.URLString][part] = struct{}{}
	}
	load.total++
	load.running[endpoint.Name]++
	return domain.NewPlace(endpoint, func() {
		turn.note()
		a.mu.Lock()
		load.total--
		if load.running[endpoint.Name]--; load.running[endpoint.Name] == 0 {
			delete(load.running, endpoint.Name)
		}
		delete(a.contexts[endpoint.URLString], part)
		a.mu.Unlock()
		if a.priority != nil {
			a.priority.ranks.add(endpoint.URLString, rank, whole, -1)
		}
		a.DecrementConnections(endpoint)
	})
}

// Admit implements domain.Admitter.
func (a *Admission) Admit(ctx context.Context, ticket *domain.Ticket, endpoints []*domain.Endpoint) (*domain.Place, error) {
	place, err := a.admit(ctx, ticket, endpoints)
	if err != nil {
		a.countNotStarted(ctx, ticket, err)
	}
	return place, err
}

// countNotStarted leaves out the refusals after which the same request is tried again: with
// NoWait here, and by the other Olla that forwarded it.
func (a *Admission) countNotStarted(ctx context.Context, ticket *domain.Ticket, err error) {
	if ticket.NoWait || domain.IsViaOlla(ctx) {
		return
	}
	_, refused := errors.AsType[*domain.AdmissionError](err)
	if !refused && ctx.Err() == nil {
		return // no place was looked for
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if load := a.load(domain.ClientFrom(ctx)); refused {
		load.notStarted.Refused++
	} else {
		load.notStarted.GivenUp++
	}
}

func (a *Admission) admit(ctx context.Context, ticket *domain.Ticket, endpoints []*domain.Endpoint) (*domain.Place, error) {
	if !a.cfg.Enabled {
		return a.admitNow(ctx, endpoints)
	}

	w := &waiter{
		ctx: ctx, ticket: ticket, client: domain.ClientFrom(ctx), since: time.Now(),
		endpoints: make(map[string]*domain.Endpoint, len(endpoints)), done: make(chan struct{}), rank: defaultQueueRank,
	}
	for _, endpoint := range endpoints {
		w.endpoints[endpoint.URLString] = endpoint
	}
	if rank, ok := constants.GetRequestRank(ctx); ok {
		w.rank = rank.Rank
	}
	if a.sticky != nil {
		w.home = a.sticky.pinFor(ctx, endpoints)
	}

	live := a.live()
	a.mu.Lock()
	w.load = a.load(w.client)
	a.number(w)
	// Ahead of the dispatch, so that the request takes its turn among those that wait.
	a.enqueue(w)
	a.dispatch(live)
	if w.finished() {
		a.mu.Unlock()
		return w.place, w.err
	}
	left := a.cfg.MaxWait - ticket.Waited
	if refusal := a.refusal(w, left); refusal != nil {
		a.dequeue(w)
		a.mu.Unlock()
		return nil, refusal
	}
	if !a.dispatching {
		a.dispatching = true
		go a.dispatchLoop()
	}
	waiting := len(a.waiting)
	a.mu.Unlock()

	a.logWaiting(w, waiting)
	return a.wait(w, left)
}

// number gives a request its turn, which it keeps when it asks again. The caller holds the
// lock.
func (a *Admission) number(w *waiter) {
	if w.ticket.Number != 0 {
		return
	}
	a.lastNumber++
	w.ticket.Number, w.ticket.Arrived = a.lastNumber, w.since
	if key := constants.GetStickyAffinity(w.ctx).Key; key != "" {
		if first, ok := a.late[key]; ok {
			w.ticket.Arrived = first
			delete(a.late, key)
		}
	}
}

// refusal says why w may not wait, or returns nil. The caller holds the lock.
func (a *Admission) refusal(w *waiter, left time.Duration) error {
	busy := &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited,
		Reason: "every host for this request is busy, try again later",
	}
	switch {
	case a.closed:
		busy.Reason, busy.RetryAfter = shuttingDown, limitRetryAfter
	case domain.IsViaOlla(w.ctx):
		// The other Olla has the client and its other hosts, so the waiting is done there.
		busy.RetryAfter = peerRetryAfter
	case w.ticket.NoWait:
	case left <= 0:
		a.timedOut(w)
	case a.cfg.MaxQueuedPerClient > 0 && w.load.waiting > a.cfg.MaxQueuedPerClient:
		busy.Status = http.StatusTooManyRequests
		busy.Reason = "this API key has too many requests waiting"
	case a.cfg.MaxQueued > 0 && len(a.waiting) > a.cfg.MaxQueued,
		a.queuedBytes > a.cfg.MaxQueuedBytes && len(a.waiting) > 1:
		busy.Reason = "too many requests are waiting, try again later"
	default:
		return nil
	}
	return busy
}

// timedOut makes the client's next try a better one: it counts as waiting since this one
// arrived, and a conversation no longer insists on its endpoint. The caller holds the lock.
func (a *Admission) timedOut(w *waiter) {
	affinity := constants.GetStickyAffinity(w.ctx)
	if affinity.Key == "" {
		return
	}
	now := time.Now()
	for key, first := range a.late {
		if now.Sub(first) > a.cfg.MaxWait+a.cfg.RetryAfter+lateEntryAge {
			delete(a.late, key)
		}
	}
	a.late[affinity.Key] = w.ticket.Arrived
	if w.home.url != "" && a.sticky != nil {
		a.sticky.unpin(affinity)
	}
}

func (a *Admission) wait(w *waiter, left time.Duration) (*domain.Place, error) {
	timer := time.NewTimer(left)
	defer timer.Stop()
	defer func() { w.ticket.Waited += time.Since(w.since) }()

	select {
	case <-w.done:
	case <-w.ctx.Done():
	case <-timer.C:
	}
	if w.ctx.Err() != nil {
		a.mu.Lock()
		if !w.finished() {
			a.dequeue(w)
		}
		a.mu.Unlock()
		if w.place != nil { // granted just as the client left
			w.place.Release()
		}
		return nil, fmt.Errorf("request cancelled while waiting: %w", w.ctx.Err())
	}

	live := a.live()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !w.finished() {
		// Out of time: a conversation may go anywhere now.
		w.anywhere = true
		a.dispatch(live)
	}
	if w.finished() {
		return w.place, w.err
	}
	a.dequeue(w)
	a.timedOut(w)
	return nil, &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited + time.Since(w.since),
		Reason: "no host for this request became free in time, try again later",
	}
}

func (w *waiter) finished() bool { return w.place != nil || w.err != nil }

func (a *Admission) enqueue(w *waiter) {
	a.waiting = append(a.waiting, w)
	a.queuedBytes += w.ticket.BodyBytes
	w.load.waiting++
}

func (a *Admission) dequeue(w *waiter) {
	if i := slices.Index(a.waiting, w); i >= 0 {
		a.waiting = slices.Delete(a.waiting, i, i+1)
		a.queuedBytes -= w.ticket.BodyBytes
		w.load.waiting--
	}
}

// dispatchLoop runs while requests wait.
func (a *Admission) dispatchLoop() {
	ticker := time.NewTicker(admissionTick)
	defer ticker.Stop()
	for {
		select {
		case <-a.kick:
		case <-ticker.C:
		}
		// Not under the lock: it may read hold files.
		live := a.live()
		a.mu.Lock()
		a.dispatch(live)
		if len(a.waiting) == 0 {
			a.dispatching = false
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
	}
}

// dispatch gives every waiting request a place that can have one, the most important first
// and then in order of arrival. One that has to go on waiting holds up nobody else, since
// it waits for different endpoints. The caller holds the lock.
func (a *Admission) dispatch(live []*domain.Endpoint) {
	now := time.Now()
	order := slices.Clone(a.waiting)
	slices.SortFunc(order, func(x, y *waiter) int {
		return cmp.Or(cmp.Compare(a.urgency(y, now), a.urgency(x, now)), cmp.Compare(x.ticket.Number, y.ticket.Number))
	})
	a.waitedFor = make(map[string]int)
	for _, w := range order {
		if w.ctx.Err() != nil {
			continue
		}
		endpoint := a.findPlace(w, live, now)
		if endpoint == nil {
			if w.hopeless(live) {
				w.err = &domain.AdmissionError{
					Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited + now.Sub(w.since),
					Reason: "the model could not be loaded, and no other host has it",
				}
				a.dequeue(w)
				close(w.done)
			}
			continue
		}
		var turn *turnEnd
		var undo func()
		if a.sticky != nil {
			turn, undo = a.sticky.settle(w.ctx, w.home, endpoint.URLString, w.length())
		}
		w.place = a.occupy(w.load, endpoint, w.ticket, sentRank(w.ctx), turn)
		if undo != nil {
			w.place.OnRefusal(func() {
				undo()
				w.ticket.SentHome = true
			})
		}
		a.dequeue(w)
		close(w.done)
	}
}

// urgency is the request's rank, raised by how long it has been waiting.
func (a *Admission) urgency(w *waiter, now time.Time) int {
	if a.cfg.AgeStep <= 0 {
		return w.rank
	}
	return min(domain.MaxRank, w.rank+int(now.Sub(w.ticket.Arrived)/a.cfg.AgeStep))
}

// findPlace picks an endpoint with a free place for w, or nil. The caller holds the lock.
func (a *Admission) findPlace(w *waiter, live []*domain.Endpoint, now time.Time) *domain.Endpoint {
	if w.load.full() {
		return nil
	}
	candidates := make([]*domain.Endpoint, 0, len(live))
	var pinned *domain.Endpoint
	// Looked up here because blocked is called while the selector holds its lock.
	var declined []string
	for _, endpoint := range live {
		if _, ok := w.endpoints[endpoint.URLString]; !ok || !endpoint.Status.IsRoutable() {
			continue
		}
		if len(endpoint.Availability.Loaded(modelCandidates(w.ctx, endpoint))) == 0 {
			continue
		}
		candidates = append(candidates, endpoint)
		if a.declined(w, endpoint, now) {
			declined = append(declined, endpoint.URLString)
			continue
		}
		if endpoint.URLString == w.home.url && a.priority.mayStay(w.ctx, endpoint) {
			pinned = endpoint
		}
	}
	barred := func(e *domain.Endpoint) bool { return w.load.fullOn(e) || slices.Contains(declined, e.URLString) }
	blocked := func(e *domain.Endpoint) bool { return barred(e) || !a.contextFits(e, w.ticket.Tokens) }
	if pinned != nil && !w.anywhere {
		endpoint := a.placePinned(w, pinned, candidates, placeOptions{live: live, blocked: blocked}, now)
		if endpoint == nil && !a.pinTooSlow(w, pinned, now) {
			candidates = []*domain.Endpoint{pinned}
		}
		if endpoint == nil {
			a.noteWaiting(w, candidates, barred)
		}
		return endpoint
	}
	endpoint := a.priority.selectPlace(w.ctx, candidates, placeOptions{
		live: live, arriving: w.modelArrives(), blocked: blocked, filed: w.home.filed,
		// Another Olla has done its own waiting before it sent this.
		last:      w.anywhere,
		evictBusy: w.anywhere || domain.IsViaOlla(w.ctx) || now.Sub(w.ticket.Arrived) >= busyModelPatience,
	})
	if endpoint == nil {
		endpoint = a.priority.overtake(w.ctx, candidates, a.notAhead(w, blocked))
	}
	if endpoint == nil {
		a.noteWaiting(w, candidates, barred)
	}
	return endpoint
}

// noteWaiting notes where w could get its place, for the requests whose turn comes later.
// barred are the endpoints where only w itself is held back. The caller holds the lock.
func (a *Admission) noteWaiting(w *waiter, candidates []*domain.Endpoint, barred func(*domain.Endpoint) bool) {
	open := slices.DeleteFunc(slices.Clone(candidates), barred)
	for _, endpoint := range a.priority.holders(w.ctx, open) {
		a.waitedFor[endpoint.URLString] = max(w.rank, a.waitedFor[endpoint.URLString])
	}
}

// notAhead adds to blocked the endpoints that a more urgent request waits for, or an equal
// one that came first. If others kept going ahead of the running ones there, no place would
// ever be free for it.
//
// Waiting makes no request as urgent as one that came with the highest rank, which only
// gives way to its own kind. Somebody is waiting for its answer right now.
func (a *Admission) notAhead(w *waiter, blocked func(*domain.Endpoint) bool) func(*domain.Endpoint) bool {
	return func(e *domain.Endpoint) bool {
		rank, waited := a.waitedFor[e.URLString]
		return waited && (w.rank < domain.MaxRank || rank == domain.MaxRank) || blocked(e)
	}
}

// placePinned is findPlace for a conversation that pinned has the cache of, which is worth
// waiting for. The caller holds the lock.
func (a *Admission) placePinned(w *waiter, pinned *domain.Endpoint, candidates []*domain.Endpoint, opts placeOptions, now time.Time) *domain.Endpoint {
	if endpoint := a.returns(w, pinned, candidates, opts, now); endpoint != nil {
		return endpoint
	}
	// Its host holds the conversation's cache, which is worth waiting for. One that is
	// held, down or declining is not in this place, and the conversation moves on.
	if opts.blocked(pinned) || !a.priority.takePinned(w.ctx, pinned) {
		if a.priority.overtake(w.ctx, []*domain.Endpoint{pinned}, a.notAhead(w, opts.blocked)) != nil {
			return pinned
		}
		if !a.pinTooSlow(w, pinned, now) {
			return nil
		}
		// Another host with the model has to be free now. A move is not worth a load,
		// and none that suits means to go on waiting.
		opts.loadedOnly, opts.filed = true, w.home.filed
		endpoint := a.priority.selectPlace(w.ctx, candidates, opts)
		if endpoint == nil {
			endpoint = a.priority.overtake(w.ctx, candidates, a.notAhead(w, opts.blocked))
		}
		if endpoint != nil {
			a.logMove(w, pinned, endpoint, now)
		}
		return endpoint
	}
	return pinned
}

// pinTooSlow reports whether w has waited for its conversation's host for longer than
// reading the conversation again elsewhere is likely to take.
func (a *Admission) pinTooSlow(w *waiter, pinned *domain.Endpoint, now time.Time) bool {
	ceiling := time.Duration(a.sticky.cfg.MaxWaitSeconds) * time.Second
	if ceiling <= 0 {
		return false
	}
	if domain.IsViaOlla(w.ctx) {
		return true // it may not wait here at all, and refusing it would move it further away
	}
	tokens := w.promptTokens()
	speed := pinned.Availability.ReadSpeed(modelCandidates(w.ctx, pinned))
	if speed <= 0 {
		speed = assumedReadSpeed
	}
	reading := time.Duration(float64(tokens) / speed * float64(time.Second))
	return w.ticket.Waited+now.Sub(w.since) >= min(max(reading, minPinPatience), ceiling)
}

// promptTokens is the length of the conversation, 0 if unknown.
func (w *waiter) promptTokens() int64 { return w.length().tokens }

func (w *waiter) length() promptLength {
	if w.ticket.PromptTokens > 0 {
		return promptLength{tokens: w.ticket.PromptTokens, counted: true}
	}
	return promptLength{tokens: w.ticket.BodyBytes / bytesPerToken}
}

func (a *Admission) logMove(w *waiter, from, to *domain.Endpoint, now time.Time) {
	if a.logger == nil {
		return
	}
	a.logger.Info("Conversation moves to a free host instead of waiting on",
		"from", from.Name, "to", to.Name, "waited", (w.ticket.Waited + now.Sub(w.since)).Round(time.Millisecond).String())
}

// modelArrives reports whether an endpoint is loading a model that can answer w.
func (w *waiter) modelArrives() bool {
	for _, endpoint := range w.endpoints {
		coming := endpoint.Availability.Arriving()
		if coming != "" && slices.ContainsFunc(modelCandidates(w.ctx, endpoint), func(m string) bool { return strings.EqualFold(m, coming) }) {
			return true
		}
	}
	return false
}

// hopeless reports whether w waits for nothing but hosts that failed to load its model, or
// that were down when it came.
func (w *waiter) hopeless(live []*domain.Endpoint) bool {
	failed := false
	for url, endpoint := range w.endpoints {
		if endpoint.Availability.CannotServe(modelCandidates(w.ctx, endpoint)) {
			failed = true
			continue
		}
		if endpoint.Status.IsRoutable() || slices.ContainsFunc(live, func(e *domain.Endpoint) bool { return e.URLString == url }) {
			return false
		}
	}
	return failed
}

// admitNow applies the clients' limits to requests that do not wait.
func (a *Admission) admitNow(ctx context.Context, endpoints []*domain.Endpoint) (*domain.Place, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	load := a.load(domain.ClientFrom(ctx))
	allowed := endpoints
	if load.limits != nil {
		allowed = slices.DeleteFunc(slices.Clone(endpoints), load.fullOn)
	}
	if load.full() || (len(allowed) == 0 && len(endpoints) > 0) {
		return nil, &domain.AdmissionError{
			Status: http.StatusTooManyRequests, RetryAfter: limitRetryAfter,
			Reason: "this API key has as many requests running as it may",
		}
	}
	endpoint, err := a.Select(ctx, allowed)
	if err != nil {
		return nil, fmt.Errorf("endpoint selection failed: %w", err)
	}
	return a.occupy(load, endpoint, &domain.Ticket{}, sentRank(ctx), nil), nil
}

func (a *Admission) logWaiting(w *waiter, waiting int) {
	if a.logger == nil {
		return
	}
	fields := []any{"rank", w.rank, "waiting", waiting, "endpoints", len(w.endpoints)}
	if w.client != nil {
		fields = append(fields, "client", w.client.Name)
	}
	if model, _ := constants.GetModel(w.ctx); model != "" {
		fields = append(fields, "model", model)
	}
	if id, _ := w.ctx.Value(constants.ContextRequestIdKey).(string); id != "" {
		fields = append(fields, "request_id", id)
	}
	a.logger.Info("Request waits for a free place", fields...)
}

// Close refuses the requests that wait and all that would have to, so that a shutdown is
// not held up by requests that have not even started.
func (a *Admission) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	for _, w := range slices.Clone(a.waiting) {
		w.err = &domain.AdmissionError{
			Status: http.StatusServiceUnavailable, RetryAfter: limitRetryAfter, Reason: shuttingDown,
		}
		a.dequeue(w)
		close(w.done)
	}
}

// Stats reports what is running and waiting: for client alone, or everybody when nil.
func (a *Admission) Stats(client *domain.Client, endpoints []*domain.Endpoint) domain.AdmissionStats {
	stats := domain.AdmissionStats{Since: a.since, Enabled: a.cfg.Enabled, Clients: []domain.ClientLoad{}, Endpoints: []domain.EndpointLoad{}}
	if a.cfg.Enabled {
		stats.MaxWait = a.cfg.MaxWait.String()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	longest, now := make(map[*clientLoad]int64), time.Now()
	for _, w := range a.waiting {
		longest[w.load] = max(longest[w.load], (w.ticket.Waited + now.Sub(w.since)).Milliseconds())
	}
	if client != nil {
		load := a.load(client)
		stats.Clients = append(stats.Clients, load.report(client.Name, longest[load]))
		stats.Waiting, stats.LongestWaitMs, stats.NotStarted = load.waiting, longest[load], load.notStarted
		return stats
	}
	for name, load := range a.clients {
		stats.Clients = append(stats.Clients, load.report(name, longest[load]))
		stats.LongestWaitMs = max(stats.LongestWaitMs, longest[load])
		stats.Refused += load.notStarted.Refused
		stats.GivenUp += load.notStarted.GivenUp
	}
	slices.SortFunc(stats.Clients, func(x, y domain.ClientLoad) int { return cmp.Compare(x.Name, y.Name) })
	stats.Waiting, stats.QueuedBytes = len(a.waiting), a.queuedBytes
	if a.priority == nil {
		return stats
	}
	for _, endpoint := range endpoints {
		others := endpoint.Availability.Others()
		load := domain.EndpointLoad{
			Name: endpoint.Name, Running: a.priority.activeRequests(endpoint) - others, Others: others,
			MaxActive: a.priority.activeLimit(endpoint, ""), ReservedSlots: endpoint.ReservedSlots,
		}
		if load.MaxActive > 0 {
			load.ReservedSlots = min(load.ReservedSlots, int(load.MaxActive-1))
		}
		if use := endpoint.Availability.ContextUse(); use != nil {
			load.ContextTotal, load.ContextActive = use.Total, use.Active
		}
		stats.Endpoints = append(stats.Endpoints, load)
	}
	slices.SortFunc(stats.Endpoints, func(x, y domain.EndpointLoad) int { return cmp.Compare(x.Name, y.Name) })
	return stats
}

func (c *clientLoad) report(name string, longestWaitMs int64) domain.ClientLoad {
	load := domain.ClientLoad{Name: name, Running: c.total, Waiting: c.waiting, LongestWaitMs: longestWaitMs, NotStarted: c.notStarted}
	if c.limits == nil {
		return load
	}
	load.MaxConcurrent = c.limits.MaxConcurrent
	for endpoint, credential := range c.limits.Keychain {
		if running := c.running[endpoint]; running > 0 || credential.MaxConcurrent > 0 {
			if load.Endpoints == nil {
				load.Endpoints = make(map[string]domain.ClientEndpointLoad)
			}
			load.Endpoints[endpoint] = domain.ClientEndpointLoad{Running: running, MaxConcurrent: credential.MaxConcurrent}
		}
	}
	return load
}
