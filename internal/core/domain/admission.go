package domain

import (
	"context"
	"fmt"
	"sync"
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
}

// Place is a request's occupation of one endpoint.
type Place struct {
	Endpoint *Endpoint
	release  func()
	refused  func()
	once     sync.Once
}

// NewPlace takes what to do when the request ends.
func NewPlace(endpoint *Endpoint, release func()) *Place {
	return &Place{Endpoint: endpoint, release: release}
}

// OnRefusal says what to do if the endpoint does not take the request after all. It is for
// whoever gives the place, before it is used.
func (p *Place) OnRefusal(undo func()) { p.refused = undo }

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

// refusal is an endpoint's "not now".
type refusal struct{ at, until time.Time }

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
	if ticket, ok := ctx.Value(ticketContextKey{}).(*Ticket); ok {
		return ticket
	}
	return &Ticket{}
}

// AdmissionError means that a request was not started because there is no place for it. It
// is safe to send again.
type AdmissionError struct {
	Reason     string
	Status     int
	RetryAfter time.Duration
	Waited     time.Duration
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
