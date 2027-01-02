package domain

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Admitter is an EndpointSelector that also decides when a request may start. Its Admit
// replaces Select, IncrementConnections and DecrementConnections for requests that occupy
// a place on their endpoint.
type Admitter interface {
	EndpointSelector
	// Admit picks an endpoint and occupies a place there until the Place is released. It
	// returns an *AdmissionError when the request may not start, or the context's error.
	Admit(ctx context.Context, ticket *Ticket, endpoints []*Endpoint) (*Place, error)
	// Queues reports whether Admit waits for a free place. It then looks for itself which
	// endpoints take requests, so the ones given may include some that do not right now.
	Queues() bool
	// Leave says that the request with this ticket does not ask for another place, so that
	// nothing is kept for it any longer.
	Leave(ticket *Ticket)
}

// Place is a request's occupation of one endpoint.
type Place struct {
	Endpoint *Endpoint
	// Line is set when the place is only one in the queue of Endpoint, which is a peer.
	Line *PeerWait
	// Closing, set together with Line, ends when the wait there has to be given up. Its cause
	// is what to answer.
	Closing context.Context
	// Recall, set together with Line if the peer can give a request back, says that there is a
	// place here and that the peer is to be asked for it. The answer goes to Recalled.
	Recall   <-chan struct{}
	release  func()
	refused  func()
	began    func()
	recalled func(RecallOutcome)
	once     sync.Once
	begun    atomic.Bool
	asked    atomic.Bool // whether the request was to be given back
}

// RecallOutcome is what became of asking a peer to give back a request that waits there. What
// the request itself is answered decides whether it was started.
type RecallOutcome int

const (
	// RecallGivenBack means that the peer ends the wait, with nothing started.
	RecallGivenBack RecallOutcome = iota
	// RecallNotWaiting means that the request does not wait there: it has most likely begun.
	RecallNotWaiting
	// RecallRefused means that the peer does not take the client's key now. That says nothing
	// about the requests of others.
	RecallRefused
	// RecallFailed means that the peer could not be asked.
	RecallFailed
)

// NewPlace takes what to do when the request ends.
func NewPlace(endpoint *Endpoint, release func()) *Place {
	return &Place{Endpoint: endpoint, release: release}
}

// OnRefusal says what to do if the endpoint does not take the request after all. It is for
// whoever gives the place, before it is used.
func (p *Place) OnRefusal(undo func()) { p.refused = undo }

// OnBegin says what to do once the answer begins, for a place with a Line. It is for whoever
// gives the place, before it is used.
func (p *Place) OnBegin(note func()) { p.began = note }

// OnRecalled says what to do with the answer to a Recall. It is for whoever gives the place,
// before it is used.
func (p *Place) OnRecalled(note func(RecallOutcome)) { p.recalled = note }

// Recalling notes that the peer is being asked for the request, and WasRecalled reports it.
func (p *Place) Recalling()        { p.asked.Store(true) }
func (p *Place) WasRecalled() bool { return p.asked.Load() }

// Recalled notes what became of a Recall.
func (p *Place) Recalled(outcome RecallOutcome) {
	if p.recalled != nil {
		p.recalled(outcome)
	}
}

// GiveUp ends the wait at a peer, unless the answer has begun: then it returns false.
func (p *Place) GiveUp() bool { return p.begun.CompareAndSwap(false, true) }

// Began notes that the answer has begun, so that the request no longer waits.
func (p *Place) Began() {
	if p.begun.CompareAndSwap(false, true) && p.began != nil {
		p.began()
	}
}

// InLine reports whether the request waits at a peer, as far as is known here.
func (p *Place) InLine() bool { return p.Line != nil && !p.begun.Load() }

// Refused notes that the request got no answer here, so that nothing remains of the choice.
func (p *Place) Refused() {
	if p.refused != nil {
		p.refused()
	}
}

// Release gives the place back. Only the first call counts.
func (p *Place) Release() {
	p.once.Do(p.release)
}

// Ticket is one request's standing in the queue. It keeps its turn when the request has to
// be tried again somewhere else. Only the request's own goroutine may change it, and not
// while Admit runs.
type Ticket struct {
	// Arrived is when the request first asked for a place.
	Arrived time.Time
	// declined holds when each endpoint, by URL, turned the request away.
	declined map[string]refusal
	// lineID names the request to peers it waits at, and lineURL is the last of them.
	lineID  string
	lineURL string
	// Number orders requests of the same rank. 0 until the first Admit.
	Number uint64
	// Waited is the time spent waiting so far.
	Waited time.Duration
	// BodyBytes is the memory the request holds while it waits.
	BodyBytes int64
	// Tokens estimates the context that the request will take, answer included; 0 is unknown.
	Tokens int64
	// PromptTokens is Tokens without the answer.
	PromptTokens int64
	// SentHome is set when the host that the request's conversation was to move to did not
	// take it. The conversation then stays where it was, if it can.
	SentHome bool
	// Whole is set when the answer is sent in one piece. The client then sees nothing while it
	// is paused, and the wait for its headers may run out.
	Whole bool
	// Attempted is set when a host may have had the request already. Another Olla that takes it
	// back could not send it elsewhere then.
	Attempted bool
	// NoWait refuses the request at once when no place is free.
	NoWait bool
}

// Decline keeps the request away from an endpoint that said "not now".
func (t *Ticket) Decline(endpointURL string, until time.Time) {
	if t.declined == nil {
		t.declined = make(map[string]refusal, 1)
	}
	t.declined[endpointURL] = refusal{at: time.Now(), until: until}
}

// DeclineLine is Decline for a peer that did not even let the request wait.
func (t *Ticket) DeclineLine(endpointURL string, until time.Time) {
	t.Decline(endpointURL, until)
	refused := t.declined[endpointURL]
	refused.line = true
	t.declined[endpointURL] = refused
}

// DeclinedLine reports whether endpointURL's last "not now" was about waiting there.
func (t *Ticket) DeclinedLine(endpointURL string) bool { return t.declined[endpointURL].line }

// JoinLine notes that the request goes to wait at a peer, and returns what to ask it for.
func (t *Ticket) JoinLine(endpointURL string, longest time.Duration) PeerWait {
	if t.lineID == "" {
		t.lineID = rand.Text()
	}
	t.lineURL = endpointURL
	return PeerWait{ID: t.lineID, Longest: longest}
}

// LineURL is the peer where the request last waited, or empty.
func (t *Ticket) LineURL() string { return t.lineURL }

// refusal is an endpoint's "not now".
type refusal struct {
	at, until time.Time
	line      bool
}

// DeclinedAt is when endpointURL last turned the request away, zero if it never did.
func (t *Ticket) DeclinedAt(endpointURL string) time.Time { return t.declined[endpointURL].at }

// Declined reports whether endpointURL asked not to be tried yet.
func (t *Ticket) Declined(endpointURL string, now time.Time) bool {
	return now.Before(t.declined[endpointURL].until)
}

type ticketContextKey struct{}

// WithTicket lets several attempts at serving one request share its place in the queue.
func WithTicket(ctx context.Context, ticket *Ticket) context.Context {
	return context.WithValue(ctx, ticketContextKey{}, ticket)
}

// TicketFrom returns the request's ticket, or a new one.
func TicketFrom(ctx context.Context) *Ticket {
	if ticket := TicketOf(ctx); ticket != nil {
		return ticket
	}
	return &Ticket{}
}

// TicketOf returns the request's ticket, or nil when it has none. Unlike TicketFrom it takes no
// care of one that is not there, so that a caller that only looks costs nothing.
func TicketOf(ctx context.Context) *Ticket {
	ticket, _ := ctx.Value(ticketContextKey{}).(*Ticket)
	return ticket
}

// AdmissionError means that a request was not started because there is no place for it. It
// is safe to send again.
type AdmissionError struct {
	Reason string
	// Code names the reason for the statistics, in one word.
	Code       string
	Status     int
	RetryAfter time.Duration
	Waited     time.Duration
	// KeepsTurn is set for a request from another Olla that may be sent again at once and then
	// stands where it stood.
	KeepsTurn bool
}

// Codes of an AdmissionError.
const (
	RefusedBusy          = "busy"
	RefusedTimedOut      = "waited_too_long"
	RefusedQueueFull     = "queue_full"
	RefusedClientWaiting = "client_waiting_limit"
	RefusedClientRunning = "client_running_limit"
	RefusedNotLoaded     = "model_not_loaded"
	RefusedLoadFailed    = "load_failed"
	RefusedHostsRemoved  = "hosts_removed"
	RefusedKeyRemoved    = "key_removed"
	RefusedShuttingDown  = "shutting_down"
	// RefusedOnHold is for when every host that could have taken the request is paused.
	RefusedOnHold = "hosts_on_hold"
	// RefusedOther is for a request that never got to a host for another reason.
	RefusedOther = "other"
)

// ErrClientRemoved refuses a request whose client has been taken out of the configuration
// since it came in.
func ErrClientRemoved() *AdmissionError {
	return &AdmissionError{Status: http.StatusUnauthorized, Code: RefusedKeyRemoved, Reason: "this API key is no longer valid"}
}

func (e *AdmissionError) Error() string {
	if e.Waited > 0 {
		return fmt.Sprintf("%s (waited %s)", e.Reason, e.Waited.Round(time.Second))
	}
	return e.Reason
}

// AdmissionStats is what the queue is doing.
type AdmissionStats struct {
	// Since is when Refused and GivenUp began to count.
	Since     time.Time      `json:"since,omitzero"`
	MaxWait   string         `json:"max_wait,omitempty"`
	Clients   []ClientLoad   `json:"clients"`
	Endpoints []EndpointLoad `json:"endpoints"`
	Waiting   int            `json:"waiting"`
	// LongestWaitMs is how long the one that has waited longest has, among those counted.
	LongestWaitMs int64 `json:"longest_wait_ms,omitempty"`
	QueuedBytes   int64 `json:"queued_bytes"`
	NotStarted
	// Enabled is whether requests wait. The limits below apply without it too.
	Enabled bool `json:"enabled"`
}

// NotStarted counts the requests that never got a place, each of them once.
type NotStarted struct {
	// Refused were told to come back later, and GivenUp left while they waited.
	Refused int64 `json:"refused"`
	GivenUp int64 `json:"given_up"`
}

// ClientLoad is what one client has running and waiting. Name is empty without client keys.
type ClientLoad struct {
	Endpoints     map[string]ClientEndpointLoad `json:"endpoints,omitempty"`
	Name          string                        `json:"name"`
	Running       int                           `json:"running"`
	Waiting       int                           `json:"waiting"`
	MaxConcurrent int                           `json:"max_concurrent,omitempty"`
	LongestWaitMs int64                         `json:"longest_wait_ms,omitempty"`
	NotStarted
}

// ClientEndpointLoad is a client's part of one endpoint.
type ClientEndpointLoad struct {
	Running       int `json:"running"`
	MaxConcurrent int `json:"max_concurrent,omitempty"`
}

// EndpointLoad is how full an endpoint is.
type EndpointLoad struct {
	Name string `json:"name"`
	// Running counts this Olla's requests and Others the ones it was not asked for.
	Running       int64 `json:"running"`
	Others        int64 `json:"others"`
	MaxActive     int64 `json:"max_active,omitempty"`
	ReservedSlots int   `json:"reserved_slots,omitempty"`
	// ContextTotal and ContextActive are the tokens that fit in the endpoint's memory and
	// those that running requests take, if it says so.
	ContextTotal  int64 `json:"context_total,omitempty"`
	ContextActive int64 `json:"context_active,omitempty"`
}
