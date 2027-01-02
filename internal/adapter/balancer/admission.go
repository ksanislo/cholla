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

	// hostsPeerWait is for peers that are too old to be asked for a request back. It is how long
	// one waits there at a time while there are hosts here, and how long the first in line waits
	// here before that. It does not come back when a place here becomes free. So it must not stay
	// away for long, and somebody has to be here to take the place.
	hostsPeerWait = 5 * time.Second

	// shortWaits is how many of the most urgent requests come back that often. For the others
	// it would be too soon to get a place here, and each try is a new request for the peer.
	shortWaits = 3

	// recallPause is how long the peer is left alone after it was asked for a request that did
	// not wait there. It may still be on its way there, and younger ones would go first
	// meanwhile. But mostly it has begun and may run for minutes, and every question keeps a
	// place here empty for as long as the answer takes. So the pause doubles each time, up to
	// longestRecallPause.
	recallPause        = 50 * time.Millisecond
	longestRecallPause = 32 * time.Second

	// recallRetry is that pause when the peer did not answer or refused the key. It doubles
	// up to longestRecallPause, too.
	recallRetry = time.Second

	// reservedFor is how long a place here is kept at most for a request that waits at a peer,
	// from when the peer is asked for it.
	reservedFor = 3 * time.Second

	// turnKept is how long the turn of another Olla's request is kept after it was given
	// back. That one asks again at once if it has no place.
	turnKept = 30 * time.Second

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
	since                   time.Time // when the clients' notStarted began
	domain.EndpointSelector           // the selector behind it, for everything else

	logger logger.StyledLogger
	// closing ends with the shutdown, which is its cause.
	closing context.Context

	priority *PrioritySelector     // only with the queue
	sticky   *StickySessionWrapper // nil without sticky sessions
	// live lists the endpoints that take requests right now, for any client.
	live func() []*domain.Endpoint
	// kick wakes the dispatcher when a place was given back.
	kick    chan struct{}
	clients map[string]*clientLoad
	// groups counts what the clients of each limit_group have together, by its name.
	groups map[string]*groupLoad
	// contexts holds the running requests of each endpoint, by URL, whose length is known.
	contexts map[string]map[*contextPlace]struct{}
	// waitedFor holds, by URL, the endpoints where a request waits that has its turn before
	// the one being dispatched.
	waitedFor map[string]bool
	// full holds, by URL, the endpoints that were surelyFull when the dispatch began, or are
	// since it gave their last place away. A place that is freed meanwhile wakes the next one.
	full map[string]bool
	// late remembers when requests that ran out of time first arrived.
	late map[string]time.Time
	// turns holds the turns of requests from other Ollas that waited here and were given back,
	// by client and PeerWait.ID.
	turns map[string]keptTurn
	// handed are the requests that wait at a peer. They count here as waiting, too.
	handed map[*handover]struct{}
	// reserved are the places kept for requests that are on their way back from a peer, by
	// ticket number.
	reserved    map[uint64]*reservation
	shutDown    context.CancelCauseFunc // ends closing
	waiting     []*waiter               // by number
	cfg         config.QueueConfig
	queuedBytes int64
	lastNumber  uint64
	mu          sync.Mutex
	dispatching bool
	closed      bool
}

type clientLoad struct {
	// closing ends the waits at peers, with the shutdown or when the client is removed.
	closing context.Context
	// limits is the client as last seen; nil without client keys.
	limits *domain.Client
	// group are the counts that this client shares with the others of its limit_group, nil
	// when it stands alone.
	group *groupLoad
	end   context.CancelCauseFunc
	// running, inLine, handed, total and waiting are its own.
	usage
	notStarted domain.NotStarted
	waiting    int
}

func newUsage() usage { return usage{running: make(map[string]int), inLine: make(map[string]int)} }

// groupLoad is what the clients of one limit_group have together, so that a side with several
// keys does not get one limit for each of them.
type groupLoad struct {
	// limits are those of the last client of the group that was seen, as with a client's own.
	limits *domain.LimitGroup
	usage
}

// usage counts the requests that one client, or one group of clients, has running and in line.
// Everything in it belongs to Admission's lock.
type usage struct {
	running map[string]int // by endpoint name
	// inLine are those that wait at a peer, by its name. They may begin at any time, so they
	// count for the limits as much as those that run.
	inLine map[string]int
	// handed is all of inLine.
	handed int
	total  int
}

// begin counts a request on endpoint until release is called.
func (u *usage) begin(host string) {
	u.total++
	u.running[host]++
}

// release ends what begin counted.
func (u *usage) release(host string) {
	u.total--
	if u.running[host]--; u.running[host] == 0 {
		delete(u.running, host)
	}
}

// join counts a request that waits at a peer. It may begin at any time, so it counts for the
// limits as much as one that runs.
func (u *usage) join(host string) {
	u.handed++
	u.inLine[host]++
}

// leave ends what join counted.
func (u *usage) leave(host string) {
	u.handed--
	if u.inLine[host]--; u.inLine[host] == 0 {
		delete(u.inLine, host)
	}
}

// handover is a request that waits at a peer.
type handover struct {
	since    time.Time // when it would have begun to wait if it had never done anything else
	askAfter time.Time
	// w has a ticket of its own, since the request goes on using the other.
	w *waiter
	// group is the limit group of the request as it went in line, which it leaves when its
	// wait ends, whichever that is by then.
	group *groupLoad
	// recall tells the request that it is to come back, nil if the peer cannot be asked. It is
	// not sent before askAfter, asked counts how often it was in vain.
	recall chan struct{}
	// running is its place once the answer has begun. Until then it takes none of the peer's
	// max_active, or requests that only wait there would keep a more important one of another
	// client from getting in line.
	running *domain.Place
	peer    *domain.Endpoint
	asked   int
	over    bool // it no longer waits
}

// reservation is a place here that nobody else gets.
type reservation struct {
	giveBack func() // under Admission's lock
	expires  *time.Timer
}

// keptTurn is where a request stood.
type keptTurn struct {
	arrived, until time.Time
	number         uint64
}

// contextPlace is the part of an endpoint's context memory that one request takes.
type contextPlace struct {
	since  time.Time
	tokens int64
}

// waiter is a request without a place. Everything in it belongs to Admission's lock.
type waiter struct {
	since     time.Time
	ctx       context.Context
	err       error
	ticket    *domain.Ticket
	client    *domain.Client
	load      *clientLoad
	endpoints map[string]*domain.Endpoint // that may serve it, by URL, as of its arrival
	done      chan struct{}               // closed once place or err is set
	place     *domain.Place
	// peerWait is set when another Olla handed the request over to wait here.
	peerWait *domain.PeerWait
	// line is set when its place is one in the queue of a peer.
	line *domain.PeerWait
	// handover is set on the copy that stands for a request which waits at a peer.
	handover *handover
	// waitsFor is the host of the last domain.WaitFor, for the log.
	waitsFor string
	// home is where its conversation is, if that is known.
	home chatHome
	rank int
	// passes is set when another Olla sent it and does the waiting.
	passes bool
	// recalls is whether the peer where it goes to wait can be asked for it back.
	recalls bool
	// short is set when it comes back from the peer after hostsPeerWait.
	short bool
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
		groups:           make(map[string]*groupLoad),
		contexts:         make(map[string]map[*contextPlace]struct{}),
		late:             make(map[string]time.Time),
		turns:            make(map[string]keptTurn),
		handed:           make(map[*handover]struct{}),
		reserved:         make(map[uint64]*reservation),
		since:            time.Now(),
	}
	a.closing, a.shutDown = context.WithCancelCause(context.Background())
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

// NoteFailure tells the sticky wrapper that endpoint failed the chat in ctx, so the
// next turn of that chat goes elsewhere if another host can serve it.
func (a *Admission) NoteFailure(ctx context.Context, endpoint *domain.Endpoint) {
	if a.sticky != nil {
		a.sticky.NoteFailure(ctx, endpoint)
	}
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
		load = &clientLoad{usage: newUsage()}
		load.closing, load.end = context.WithCancelCause(a.closing)
		a.clients[name] = load
	}
	load.seen(client, a.closing)
	a.bind(load, client)
	return load
}

// bind puts load in the counts of the limit group that its client names now, and takes it out
// of the one it was in when the client no longer names any. The caller holds the lock.
func (a *Admission) bind(load *clientLoad, client *domain.Client) {
	current, valid := client.Current()
	a.setGroup(load, current, valid)
}

// setGroup is bind for a client that has already been looked up. The caller holds the lock.
func (a *Admission) setGroup(load *clientLoad, current *domain.Client, valid bool) {
	if !valid {
		return // an old request must not move its group
	}
	if current == nil || current.Group == nil {
		load.group = nil
		return
	}
	group, ok := a.groups[current.Group.Name]
	if !ok {
		group = &groupLoad{usage: newUsage()}
		a.groups[current.Group.Name] = group
	}
	group.limits = current.Group
	load.group = group
}

// full reports whether the client, or the group it belongs to, has all the requests running
// that it may.
func (c *clientLoad) full(w *waiter) bool {
	others := c.total + c.handed
	if w != nil && w.handover != nil {
		others--
	}
	if c.limits != nil && c.limits.MaxConcurrent > 0 && others >= c.limits.MaxConcurrent {
		return true
	}
	if group := c.group; group != nil && group.limits != nil && group.limits.MaxConcurrent > 0 {
		there := group.total + group.handed
		if w != nil && w.handover != nil && w.handover.group == group {
			// It leaves the peer's line to take a place here, so its own count does not grow.
			there--
		}
		return there >= group.limits.MaxConcurrent
	}
	return false
}

func (c *clientLoad) fullOn(endpoint *domain.Endpoint) bool {
	if c.limits != nil {
		limit := c.limits.Keychain[endpoint.Name].MaxConcurrent
		if limit > 0 && c.running[endpoint.Name]+c.inLine[endpoint.Name] >= limit {
			return true
		}
	}
	if group := c.group; group != nil && group.limits != nil {
		limit := group.limits.Hosts[endpoint.Name]
		return limit > 0 && group.running[endpoint.Name]+group.inLine[endpoint.Name] >= limit
	}
	return false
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
	leave := a.fill(endpoint, ticket, rank)
	// The group is taken now, so that a client that has left one in the config still gives
	// back what it took from it.
	group := load.group
	load.begin(endpoint.Name)
	if group != nil {
		group.begin(endpoint.Name)
	}
	return domain.NewPlace(endpoint, func() {
		turn.note()
		a.mu.Lock()
		load.release(endpoint.Name)
		if group != nil {
			group.release(endpoint.Name)
		}
		leave()
		a.mu.Unlock()
		a.wake()
	})
}

// fill takes a place on endpoint, whoever it is for, until leave is called. The caller holds
// the lock both times.
func (a *Admission) fill(endpoint *domain.Endpoint, ticket *domain.Ticket, rank int) (leave func()) {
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
	return func() {
		delete(a.contexts[endpoint.URLString], part)
		if a.priority != nil {
			a.priority.ranks.add(endpoint.URLString, rank, whole, -1)
		}
		a.EndpointSelector.DecrementConnections(endpoint)
	}
}

// Admit implements domain.Admitter.
func (a *Admission) Admit(ctx context.Context, ticket *domain.Ticket, endpoints []*domain.Endpoint) (*domain.Place, error) {
	if domain.ClientFrom(ctx).Removed() {
		return nil, domain.ErrClientRemoved()
	}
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
	if a.priority != nil {
		a.priority.noteAsked(ctx, endpoints)
	}
	ctx = namedFirst(ctx)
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
	w.passes = domain.PassesThrough(ctx)
	longest := a.cfg.MaxWait
	if asked, ok := domain.PeerWaitFrom(ctx); ok && domain.IsViaOlla(ctx) {
		w.peerWait, longest = &asked, min(longest, asked.Longest)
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
	a.unreserve(ticket.Number)
	a.dispatch(live)
	a.keepDispatching()
	if w.finished() {
		a.mu.Unlock()
		return w.place, w.err
	}
	left := longest - ticket.Waited
	if refusal := a.refusal(w, left); refusal != nil {
		a.dequeue(w)
		a.mu.Unlock()
		return nil, refusal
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
	if w.peerWait != nil {
		if kept, ok := a.turns[w.turnKey()]; ok {
			w.ticket.Number, w.ticket.Arrived = kept.number, kept.arrived
			delete(a.turns, w.turnKey())
			return
		}
	}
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
		Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited, Code: domain.RefusedBusy,
		Reason: "every endpoint for this request is busy, try again later",
	}
	switch {
	case a.closed:
		busy.Reason, busy.Code, busy.RetryAfter = shuttingDown, domain.RefusedShuttingDown, limitRetryAfter
	case w.passes:
		// The other Olla has the client and its other hosts, so the waiting is done there.
		busy.RetryAfter = peerRetryAfter
	case w.ticket.NoWait:
	case left <= 0:
		busy.KeepsTurn, busy.Code = w.peerWait != nil, domain.RefusedTimedOut
		a.timedOut(w)
	case a.clientCrowded(w):
		busy.Status, busy.Code = http.StatusTooManyRequests, domain.RefusedClientWaiting
		busy.Reason = "this API key has too many requests waiting"
	case a.crowded():
		busy.Reason, busy.Code = "too many requests are waiting, try again later", domain.RefusedQueueFull
	default:
		return nil
	}
	return busy
}

// clientCrowded reports whether w's client has more requests waiting than it may, w included.
func (a *Admission) clientCrowded(w *waiter) bool {
	return a.cfg.MaxQueuedPerClient > 0 && w.load.waiting > a.cfg.MaxQueuedPerClient
}

// crowded reports whether more requests wait than may.
func (a *Admission) crowded() bool {
	waiting := len(a.waiting) + len(a.handed)
	return a.cfg.MaxQueued > 0 && waiting > a.cfg.MaxQueued || a.queuedBytes > a.cfg.MaxQueuedBytes && waiting > 1
}

func (w *waiter) turnKey() string { return turnKey(w.client, w.peerWait.ID) }

// turnKey names a request from another Olla. The client is part of it, so that none can
// take the turn of another's request.
func turnKey(client *domain.Client, id string) string {
	var name string
	if client != nil {
		name = client.Name
	}
	return name + "\x00" + id
}

// GiveBack ends the wait of a request that another Olla handed over, and returns false if none
// of client's with that PeerWait.ID waits, or a host may have had it before. The request itself is refused with KeepsTurn. Both
// happen under the lock that places are given out under, so true means that it never started.
func (a *Admission) GiveBack(client *domain.Client, id string) bool {
	key := turnKey(client, id)
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.waiting, func(w *waiter) bool { return w.peerWait != nil && w.turnKey() == key })
	if i < 0 {
		return false
	}
	w := a.waiting[i]
	if w.ticket.Attempted {
		return false // a refusal would end it for good
	}
	a.timedOut(w)
	w.err = &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited + time.Since(w.since),
		Reason: "taken back by the Olla that it came from", KeepsTurn: true,
	}
	a.dequeue(w)
	close(w.done)
	return true
}

// timedOut makes the client's next try a better one: it counts as waiting since this one
// arrived, and a conversation no longer insists on its endpoint. The caller holds the lock.
func (a *Admission) timedOut(w *waiter) {
	if w.peerWait != nil {
		now := time.Now()
		for key, kept := range a.turns {
			if now.After(kept.until) {
				delete(a.turns, key)
			}
		}
		a.turns[w.turnKey()] = keptTurn{arrived: w.ticket.Arrived, number: w.ticket.Number, until: now.Add(turnKept)}
		return
	}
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
		// Out of time: a conversation may go anywhere now. One that another Olla sends again
		// is only out of time once it has been here for that long in all.
		w.anywhere = w.peerWait == nil || time.Since(w.ticket.Arrived) >= a.cfg.MaxWait
		a.dispatch(live)
	}
	if w.finished() {
		return w.place, w.err
	}
	a.dequeue(w)
	a.timedOut(w)
	return nil, &domain.AdmissionError{
		Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited + time.Since(w.since),
		Code: domain.RefusedTimedOut, Reason: "no host for this request became free in time, try again later", KeepsTurn: w.peerWait != nil,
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

// awaitsPlace reports whether a place that is freed here is of use to a request that waits, here
// or at a peer. The caller holds the lock.
func (a *Admission) awaitsPlace() bool {
	if len(a.waiting) > 0 {
		return true
	}
	for h := range a.handed {
		if h.recall != nil {
			return !a.closed
		}
	}
	return false
}

// keepDispatching has dispatchLoop run while it is needed. The caller holds the lock.
func (a *Admission) keepDispatching() {
	if !a.dispatching && a.awaitsPlace() {
		a.dispatching = true
		go a.dispatchLoop()
	}
}

// dispatchLoop runs while requests wait for a place here.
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
		if !a.awaitsPlace() {
			a.dispatching = false
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
	}
}

// dispatch gives every waiting request a place that can have one, the most important first
// and then in order of arrival. One that has to go on waiting holds up nobody else, since
// it waits for different endpoints. Those that wait at a peer have their turn among the others:
// a place here is then kept for them until they are back. The caller holds the lock.
func (a *Admission) dispatch(live []*domain.Endpoint) {
	now := time.Now()
	order := slices.Clone(a.waiting)
	for h := range a.handed {
		if h.recall != nil && a.reserved[h.w.ticket.Number] == nil && !now.Before(h.askAfter) && h.mayAsk() {
			order = append(order, h.w)
		}
	}
	slices.SortFunc(order, func(x, y *waiter) int {
		return a.before(x, y, now)
	})
	a.waitedFor, a.full = make(map[string]bool), make(map[string]bool, len(live))
	for _, endpoint := range live {
		a.full[endpoint.URLString] = a.priority.surelyFull(endpoint)
	}
	for _, w := range order {
		if w.ctx.Err() != nil {
			continue
		}
		if w.handover != nil {
			a.takeBack(w.handover, live, now)
			continue
		}
		if err := a.obsolete(w, now); err != nil {
			a.refuse(w, err)
			continue
		}
		endpoint := a.findPlace(w, live, now)
		if endpoint == nil {
			if w.hopeless(live) {
				a.refuse(w, &domain.AdmissionError{
					Status: http.StatusServiceUnavailable, RetryAfter: a.cfg.RetryAfter, Waited: w.ticket.Waited + now.Sub(w.since),
					Code: domain.RefusedLoadFailed, Reason: "the model could not be loaded, and no other host has it",
				})
			}
			continue
		}
		var turn *turnEnd
		var undo func()
		if a.sticky != nil {
			turn, undo = a.sticky.settle(w.ctx, w.home, endpoint, w.length())
		}
		if w.line != nil {
			w.place = a.handOver(w, endpoint, turn)
		} else {
			w.place = a.occupy(w.load, endpoint, w.ticket, rankAt(w.ctx, endpoint), turn)
			a.full[endpoint.URLString] = a.priority.surelyFull(endpoint)
		}
		if undo != nil {
			w.place.OnRefusal(func() {
				undo()
				// To have waited in vain says nothing against the host.
				w.ticket.SentHome = w.ticket.SentHome || w.line == nil
			})
		}
		a.dequeue(w)
		close(w.done)
	}
}

// before orders requests by whose turn is first.
func (a *Admission) before(x, y *waiter, now time.Time) int {
	return cmp.Or(cmp.Compare(a.urgency(y, now), a.urgency(x, now)), cmp.Compare(x.ticket.Number, y.ticket.Number))
}

// urgency is the request's rank, raised by how long it has been waiting, up to MaxWaitedRank.
func (a *Admission) urgency(w *waiter, now time.Time) int {
	if a.cfg.AgeStep <= 0 || w.rank >= domain.MaxWaitedRank {
		return w.rank
	}
	return min(domain.MaxWaitedRank, w.rank+int(now.Sub(w.ticket.Arrived)/a.cfg.AgeStep))
}

// findPlace picks an endpoint with a free place for w, or nil. For a request that waits at a
// peer it only looks whether there is one here, and changes nothing. The caller holds the lock.
func (a *Admission) findPlace(w *waiter, live []*domain.Endpoint, now time.Time) *domain.Endpoint {
	look := w.handover != nil
	if w.load.full(w) {
		return nil
	}
	candidates, declined, pinned := a.candidatesFor(w.ctx, w, live, now)
	barred := func(e *domain.Endpoint) bool { return w.load.fullOn(e) || slices.Contains(declined, e.URLString) }
	blocked := func(e *domain.Endpoint) bool { return barred(e) || !a.contextFits(e, w.ticket.Tokens) }
	if pinned != nil && !w.anywhere {
		endpoint := a.placePinned(w, pinned, candidates, placeOptions{live: live, blocked: blocked, look: look}, now)
		if endpoint == nil {
			if a.pinTooSlow(w, pinned, now) {
				endpoint = a.placeWithBetter(w, live, placeOptions{live: live, blocked: blocked, look: look}, now)
			} else {
				candidates = []*domain.Endpoint{pinned}
			}
		}
		if endpoint == nil {
			endpoint = a.waitElsewhere(w, candidates, barred, now)
		}
		return endpoint
	}
	opts := placeOptions{live: live, look: look, arriving: w.modelArrives(), blocked: blocked, filed: w.home.filed,
		tokens: w.ticket.PromptTokens}
	endpoint := a.priority.overtakePreferred(w.ctx, candidates, blocked, a.notAhead(blocked), look)
	// With many waiting, most find everything full. Weighing up the models takes long then.
	if endpoint == nil && a.mayHavePlace(w.ctx, candidates) {
		// Another Olla has done its own waiting before it sent this.
		opts.last = w.anywhere
		evictBusy := w.anywhere || w.passes || now.Sub(w.ticket.Arrived) >= busyModelPatience
		opts.evictBusy = evictBusy && orBetter(w.ctx) == nil || a.priority.overdue(w.ctx, now)
		var waits *domain.WaitFor
		opts.waits = &waits
		endpoint = a.priority.selectPlace(w.ctx, candidates, opts)
		opts.waits = nil
		if !look {
			a.noteWaitFor(w, waits, now)
		}
		if endpoint == nil && evictBusy && !opts.evictBusy {
			// Before what others are running has to end, a better model will do.
			if endpoint = a.placeWithBetter(w, live, opts, now); endpoint == nil {
				opts.evictBusy = true
				endpoint = a.priority.selectPlace(w.ctx, candidates, opts)
			}
		}
	}
	if endpoint == nil {
		endpoint = a.placeWithBetter(w, live, opts, now)
	}
	if endpoint == nil {
		endpoint = a.priority.overtake(w.ctx, candidates, a.notAhead(blocked), look)
	}
	if endpoint == nil {
		endpoint = a.waitElsewhere(w, candidates, barred, now)
	}
	return endpoint
}

// mayHavePlace reports whether it is worth looking for a place among candidates. The caller
// holds the lock.
func (a *Admission) mayHavePlace(ctx context.Context, candidates []*domain.Endpoint) bool {
	if slices.ContainsFunc(candidates, func(e *domain.Endpoint) bool { return !a.full[e.URLString] }) {
		return true
	}
	return slices.ContainsFunc(candidates, func(e *domain.Endpoint) bool { return e.Peer }) && !a.priority.weighsModels(ctx, candidates)
}

// candidatesFor returns the endpoints of live that can serve w, those of them, by URL, that it
// may not go to now, and the one where its conversation is, if it may stay there. For a request
// that waits at a peer no peer is open. ctx says which models count. The caller holds the lock.
func (a *Admission) candidatesFor(ctx context.Context, w *waiter, live []*domain.Endpoint, now time.Time) (candidates []*domain.Endpoint, declined []string, pinned *domain.Endpoint) {
	candidates = make([]*domain.Endpoint, 0, len(live))
	for _, endpoint := range live {
		if _, ok := w.endpoints[endpoint.URLString]; !ok || !endpoint.Status.IsRoutable() || !domain.MayUse(ctx, endpoint) {
			continue
		}
		if len(endpoint.Availability.Loaded(modelCandidates(ctx, endpoint))) == 0 {
			continue
		}
		candidates = append(candidates, endpoint)
		closed := w.handover != nil && endpoint.Peer
		if closed || a.declined(w, endpoint, now) {
			// Looked up here because blocked is called while the selector holds its lock.
			declined = append(declined, endpoint.URLString)
			if !closed {
				continue
			}
		}
		if endpoint.URLString == w.home.url && a.priority.mayStay(ctx, endpoint) {
			pinned = endpoint
		}
	}
	return candidates, declined, pinned
}

// waitElsewhere is for a request without a place at any of candidates. It returns the peer
// to wait at, having set w.line, or nil if w goes on waiting here.
//
// A request waits in one queue at a time. This one hears at once of a place here or at a
// peer, but at a full peer others stand in line, and a freed place there is theirs before a
// request from here can ask for it. One in line there keeps its turn here, too: see takeBack.
func (a *Admission) waitElsewhere(w *waiter, candidates []*domain.Endpoint, barred func(*domain.Endpoint) bool, now time.Time) *domain.Endpoint {
	if w.handover != nil {
		return nil // it does already
	}
	if endpoint := a.joinLine(w, candidates, now); endpoint != nil {
		return endpoint
	}
	a.noteWaiting(w, candidates, barred)
	return nil
}

func (a *Admission) joinLine(w *waiter, candidates []*domain.Endpoint, now time.Time) *domain.Endpoint {
	longest := a.cfg.MaxWait - w.ticket.Waited - now.Sub(w.since)
	if w.ticket.NoWait || longest < domain.PeerWaitShortest || a.closed || a.clientCrowded(w) || a.crowded() || domain.IsViaOlla(w.ctx) {
		return nil
	}
	var first bool // of those that wait for the hosts here, and not for long yet
	if own := domain.WithoutPeers(candidates); len(own) > 0 && now.Sub(w.since) < hostsPeerWait {
		first = !slices.ContainsFunc(own, func(e *domain.Endpoint) bool { return a.waitedFor[e.URLString] })
	}
	peers := slices.DeleteFunc(slices.Clone(candidates), func(e *domain.Endpoint) bool {
		// One that just had no place after all may still let the request wait.
		return !e.Peer || w.load.fullOn(e) || w.ticket.DeclinedLine(e.URLString) && a.declined(w, e, now) ||
			first && !a.priority.recallsAt(e.URLString) || a.lineIsLong(w, e, now)
	})
	if len(peers) == 0 {
		return nil
	}
	endpoint, patience := a.priority.lineAtPeer(w.ctx, peers, w.ticket.LineURL(), a.handedTo)
	if endpoint == nil {
		return nil
	}
	longest = min(longest, patience)
	w.recalls = a.priority.recallsAt(endpoint.URLString)
	if !w.recalls && w.hasOwnHost() {
		if w.short = a.moreUrgent(w, now) < shortWaits; w.short {
			longest = min(longest, hostsPeerWait)
		}
	}
	line := w.ticket.JoinLine(endpoint.URLString, longest)
	w.line = &line
	return endpoint
}

// lineIsLong reports whether endpoint, a peer, has a request in line for each of its places
// that goes before w. Every place that is freed there then finds one, and more would gain
// nothing by standing there. Those that wait here instead can take whatever is free first.
//
// Of a request whose answer comes in one piece nobody here knows when it has begun, so as many
// of those as the peer has places count as running. The caller holds the lock.
func (a *Admission) lineIsLong(w *waiter, endpoint *domain.Endpoint, now time.Time) bool {
	var streamed, whole int
	for h := range a.handed {
		switch {
		case h.peer.URLString != endpoint.URLString || a.before(h.w, w, now) > 0:
		case h.w.ticket.Whole:
			whole++
		default:
			streamed++
		}
	}
	if streamed+whole == 0 {
		return false
	}
	places := a.priority.linePlaces(w.ctx, endpoint)
	return streamed+max(0, whole-places) >= places
}

// hasOwnHost reports whether a host here may serve w sooner or later, a held one included.
func (w *waiter) hasOwnHost() bool {
	for _, endpoint := range w.endpoints {
		if !endpoint.Peer && endpoint.Status.IsRoutable() {
			return true
		}
	}
	return false
}

// mayAsk reports whether the peer may still be asked for h. One that is no longer configured, or
// not for this client, gets no more questions and no key: the wait there runs its course.
func (h *handover) mayAsk() bool { return domain.MayUse(h.w.ctx, h.peer) }

// takeBack asks for h back if there is a place here for it, and keeps that place meanwhile.
// The peer ends the wait only if it has not given the request to a host, and says so in its
// answer to the request itself. If it is too late the answer comes from there. The caller
// holds the lock.
func (a *Admission) takeBack(h *handover, live []*domain.Endpoint, now time.Time) {
	endpoint := a.findPlace(h.w, live, now)
	if endpoint == nil {
		return
	}
	select {
	case h.recall <- struct{}{}:
	default:
		return // the last one was not even seen
	}
	number := h.w.ticket.Number
	kept := &reservation{giveBack: a.fill(endpoint, h.w.ticket, rankAt(h.w.ctx, endpoint))}
	kept.expires = time.AfterFunc(reservedFor, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.reserved[number] == kept {
			h.askAfter = time.Now().Add(recallRetry)
			a.unreserve(number)
		}
	})
	a.reserved[number] = kept
	a.full[endpoint.URLString] = a.priority.surelyFull(endpoint)
}

// recalled notes what the peer said when it was asked for h back.
func (a *Admission) recalled(h *handover, outcome domain.RecallOutcome) {
	if outcome == domain.RecallGivenBack {
		return // the place is for when it is back
	}
	if outcome == domain.RecallFailed && h.mayAsk() {
		a.priority.recallFailed(h.w.ticket.LineURL())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if h.over {
		return // whatever is kept by now is for its next attempt
	}
	pause := recallRetry
	if outcome == domain.RecallNotWaiting {
		pause = recallPause
	}
	pause = min(pause<<min(h.asked, 10), longestRecallPause)
	h.askAfter = time.Now().Add(pause)
	h.asked++
	time.AfterFunc(pause, a.wake) // the ticks are too far apart for a short one
	a.unreserve(h.w.ticket.Number)
}

// Leave implements domain.Admitter: a request that was asked back may end without coming for its
// place here, for example because the peer has cut the connection.
func (a *Admission) Leave(ticket *domain.Ticket) {
	if ticket.Number == 0 {
		return // it was never in the queue
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unreserve(ticket.Number)
}

// unreserve gives up the place that is kept for a request, if there is one. The caller holds
// the lock.
func (a *Admission) unreserve(number uint64) {
	if kept, ok := a.reserved[number]; ok {
		delete(a.reserved, number)
		kept.expires.Stop()
		kept.giveBack()
		a.wake()
	}
}

// moreUrgent counts the requests that come back from a peer soon and go before w. The caller
// holds the lock.
func (a *Admission) moreUrgent(w *waiter, now time.Time) (count int) {
	for h := range a.handed {
		if h.w.short && a.before(h.w, w, now) < 0 {
			count++
		}
	}
	return count
}

// handedTo counts the requests that wait at a peer. The caller holds the lock.
func (a *Admission) handedTo(endpoint *domain.Endpoint) (waiting int64) {
	for h := range a.handed {
		if h.w.ticket.LineURL() == endpoint.URLString {
			waiting++
		}
	}
	return waiting
}

// handOver gives w, which has left the queue here, a place in the queue of a peer. It goes on
// counting as waiting here until the answer begins, and only then as running. The caller
// holds the lock.
func (a *Admission) handOver(w *waiter, endpoint *domain.Endpoint, turn *turnEnd) *domain.Place {
	stands, ticket := *w, *w.ticket
	h := &handover{since: w.since.Add(-w.ticket.Waited), w: &stands, peer: endpoint, group: w.load.group}
	stands.ticket, stands.handover = &ticket, h
	if w.recalls {
		h.recall = make(chan struct{}, 1)
	}
	a.handed[h] = struct{}{}
	a.queuedBytes += w.ticket.BodyBytes
	w.load.waiting++
	w.load.join(endpoint.Name)
	if h.group != nil {
		h.group.join(endpoint.Name)
	}
	place := domain.NewPlace(endpoint, func() {
		a.mu.Lock()
		waited := a.leaveLine(h)
		a.mu.Unlock()
		if waited && w.ctx.Err() != nil {
			a.countNotStarted(w.ctx, w.ticket, w.ctx.Err())
		}
		if h.running == nil {
			turn.note()
			a.wake() // there is room for another one to wait
			return
		}
		h.running.Release()
	})
	place.Line, place.Closing, place.Recall = w.line, w.load.closing, h.recall
	place.OnRecalled(func(outcome domain.RecallOutcome) { a.recalled(h, outcome) })
	place.OnBegin(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.leaveLine(h) {
			h.running = a.occupy(w.load, endpoint, &ticket, rankAt(w.ctx, endpoint), turn)
			a.unreserve(ticket.Number)
		}
	})
	return place
}

// leaveLine ends the wait of h, and returns false if it had ended. The caller holds the lock.
func (a *Admission) leaveLine(h *handover) bool {
	if h.over {
		return false
	}
	h.over = true
	delete(a.handed, h)
	a.queuedBytes -= h.w.ticket.BodyBytes
	h.w.load.waiting--
	h.w.load.leave(h.peer.Name)
	if h.group != nil {
		h.group.leave(h.peer.Name)
	}
	return true
}

// noteWaiting notes where w could get its place, for the requests whose turn comes later.
// barred are the endpoints where only w itself is held back. The caller holds the lock.
func (a *Admission) noteWaiting(w *waiter, candidates []*domain.Endpoint, barred func(*domain.Endpoint) bool) {
	open := slices.DeleteFunc(slices.Clone(candidates), barred)
	// Among many that wait, most come after others for the same places. Finding out which of
	// the places suit w takes long and would change nothing then.
	if !slices.ContainsFunc(open, func(e *domain.Endpoint) bool { return !a.waitedFor[e.URLString] }) {
		return
	}
	for _, endpoint := range a.priority.holders(w.ctx, open) {
		a.waitedFor[endpoint.URLString] = true
	}
}

// notAhead adds to blocked the endpoints that a request waits for whose turn is before that of
// the one being dispatched. If others kept going ahead of the running ones there, no place
// would ever be free for it.
func (a *Admission) notAhead(blocked func(*domain.Endpoint) bool) func(*domain.Endpoint) bool {
	return func(e *domain.Endpoint) bool {
		return a.waitedFor[e.URLString] || blocked(e)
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
	if opts.blocked(pinned) || !a.priority.takePinned(w.ctx, pinned, opts.look) {
		if a.priority.overtake(w.ctx, []*domain.Endpoint{pinned}, a.notAhead(opts.blocked), opts.look) != nil {
			return pinned
		}
		if !a.pinTooSlow(w, pinned, now) {
			return nil
		}
		// Another host with the model has to be free now. A move is not worth a load,
		// and none that suits means to go on waiting.
		opts.loadedOnly, opts.filed = true, w.home.filed
		endpoint := a.priority.overtakePreferred(w.ctx, candidates, opts.blocked, a.notAhead(opts.blocked), opts.look)
		if endpoint == nil {
			endpoint = a.priority.selectPlace(w.ctx, candidates, opts)
		}
		if endpoint == nil {
			endpoint = a.priority.overtake(w.ctx, candidates, a.notAhead(opts.blocked), opts.look)
		}
		if endpoint != nil && !opts.look {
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
	if w.passes {
		return true // it may not wait here at all, and refusing it would move it further away
	}
	tokens := w.promptTokens()
	speed := pinned.Availability.ReadSpeed(modelCandidates(w.ctx, pinned))
	if speed <= 0 {
		speed = assumedReadSpeed
	}
	reading := time.Duration(float64(tokens) / speed * float64(time.Second))
	waited := w.ticket.Waited + now.Sub(w.since)
	if w.peerWait != nil {
		waited = now.Sub(w.ticket.Arrived) // its earlier tries have tickets of their own
	}
	return waited >= min(max(reading, minPinPatience), ceiling)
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
	a.logger.Info("Conversation moves to a free endpoint instead of waiting on",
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
		if endpoint.Availability.Removed() || lacks(w.ctx, endpoint) {
			continue
		}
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
	if load.full(nil) || (len(allowed) == 0 && len(endpoints) > 0) {
		return nil, &domain.AdmissionError{
			Status: http.StatusTooManyRequests, RetryAfter: limitRetryAfter,
			Code: domain.RefusedClientRunning, Reason: "this API key has as many requests running as it may",
		}
	}
	endpoint, err := a.Select(ctx, allowed)
	if err != nil {
		return nil, fmt.Errorf("endpoint selection failed: %w", err)
	}
	return a.occupy(load, endpoint, &domain.Ticket{}, rankAt(ctx, endpoint), nil), nil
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
	refusal := &domain.AdmissionError{Status: http.StatusServiceUnavailable, RetryAfter: limitRetryAfter, Code: domain.RefusedShuttingDown, Reason: shuttingDown}
	a.shutDown(refusal) // for those that wait at a peer
	for _, w := range slices.Clone(a.waiting) {
		a.refuse(w, refusal)
	}
	a.wake() // so that dispatchLoop ends
}

// Stats reports what is running and waiting: for client alone, or everybody when nil.
func (a *Admission) Stats(client *domain.Client, endpoints []*domain.Endpoint) domain.AdmissionStats {
	stats := domain.AdmissionStats{Since: a.since, Enabled: a.cfg.Enabled, Clients: []domain.ClientLoad{}, Endpoints: []domain.EndpointLoad{}}
	if a.cfg.Enabled {
		stats.MaxWait = a.cfg.MaxWait.String()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.forgetIdle()
	longest, now := make(map[*clientLoad]int64), time.Now()
	for h := range a.handed {
		longest[h.w.load] = max(longest[h.w.load], now.Sub(h.since).Milliseconds())
	}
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
	stats.Waiting, stats.QueuedBytes = len(a.waiting)+len(a.handed), a.queuedBytes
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
