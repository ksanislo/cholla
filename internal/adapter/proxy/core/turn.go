package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// turn gets one request its places, one for each attempt.
type turn struct {
	sent     time.Time
	selector domain.EndpointSelector
	// admitter is set when the request needs admission to a place.
	admitter domain.Admitter
	ticket   *domain.Ticket
	// line is set while the last place was one in a peer's queue, which took it at sent.
	line *domain.PeerWait
	// recalled, set together with line, says whether that peer was asked for the request back.
	recalled func() bool
	// queues is set when the admitter waits, and looks for itself which endpoints are up.
	queues bool
}

func newTurn(ctx context.Context, r *http.Request, selector domain.EndpointSelector, body []byte) turn {
	t := turn{selector: selector}
	if admitter, ok := selector.(domain.Admitter); ok && Generates(r.Method, r.URL.Path) {
		t.admitter, t.queues = admitter, admitter.Queues()
		t.ticket = domain.TicketFrom(ctx)
		t.ticket.BodyBytes, t.ticket.Whole = int64(len(body)), answersWhole(r.URL.Path, body)
	}
	return t
}

// answersWhole reports whether the answer to a request comes in one piece.
func answersWhole(path string, body []byte) bool {
	if stream := gjson.GetBytes(body, "stream"); stream.IsBool() {
		return !stream.Bool()
	}
	// Only Ollama's own API streams unless it is told not to.
	path = strings.TrimSuffix(path, "/")
	return !strings.HasSuffix(path, "/api/chat") && !strings.HasSuffix(path, "/api/generate")
}

// measure tells the queue how much context memory the request will take.
func (t *turn) measure(ctx context.Context, h *RetryHandler, endpoints []*domain.Endpoint, model string, body []byte) {
	if t.queues {
		t.ticket.PromptTokens, t.ticket.Tokens = h.tokensToPlace(ctx, endpoints, model, body)
	}
}

// accepting leaves out the endpoints that do not take requests right now, unless the
// admitter does that when a place is free.
func (t *turn) accepting(ctx context.Context, endpoints []*domain.Endpoint, model string) []*domain.Endpoint {
	if t.queues {
		return endpoints
	}
	return acceptingRequests(ctx, endpoints, model)
}

// take picks an endpoint and counts the request there until the place is released.
func (t *turn) take(ctx context.Context, endpoints []*domain.Endpoint, stats *ports.RequestStats) (*domain.Place, error) {
	// A host is named for the attempt that chose it, so each attempt starts with an empty
	// name. Otherwise an answer that came after a retry would name a host the request never
	// went to, although that host is what the routing departed from.
	if note := constants.GetHostChoice(ctx); note != nil {
		note.Host, note.Reason = "", ""
	}
	if t.admitter == nil {
		endpoint, err := t.selector.Select(ctx, endpoints)
		if err != nil {
			return nil, fmt.Errorf("endpoint selection failed: %w", err)
		}
		t.selector.IncrementConnections(endpoint)
		return domain.NewPlace(endpoint, func() { t.selector.DecrementConnections(endpoint) }), nil
	}

	t.ticket.Attempted = stats != nil && stats.Attempted
	place, err := t.admitter.Admit(ctx, t.ticket, endpoints)
	t.line, t.sent = nil, time.Now()
	if place != nil {
		t.line, t.recalled = place.Line, place.WasRecalled
	}
	if stats != nil {
		stats.QueueMs = t.ticket.Waited.Milliseconds()
	}
	if err != nil && t.ticket.NoWait {
		return nil, &ExhaustedError{err: err} // the caller has another way to serve it
	}
	return place, err
}

// leave is for the end of the request, whatever became of it.
func (t *turn) leave() {
	if t.admitter != nil {
		t.admitter.Leave(t.ticket)
	}
}

// ended picks what to answer when the wait for a place ends. That the request was too large
// for a peer says more than that the hosts left did not become free in time.
func (t *turn) ended(err, refusal error) error {
	busy, timedOut := errors.AsType[*domain.AdmissionError](err)
	tooLarge, refused := errors.AsType[*RefusalError](refusal)
	if timedOut && busy.Waited > 0 && !t.ticket.NoWait && refused && tooLarge.Status == http.StatusRequestEntityTooLarge {
		return refusal
	}
	return err
}

// decline keeps the request in the queue after endpoint said "not now", but away from it
// for as long as it asked. It returns false when the endpoint will not take it later either.
func (t *turn) decline(endpoint *domain.Endpoint, err error) bool {
	refusal, ok := errors.AsType[*RefusalError](err)
	if !t.queues || !ok {
		return false
	}
	var waited time.Duration
	if t.line != nil {
		// Whatever the peer says after that, the request may not wait as long again here.
		waited = time.Since(t.sent)
		t.ticket.Waited += waited
	}
	// A peer refuses for many reasons. Only these pass with time.
	if !errors.Is(err, ErrUnavailable) && refusal.Status != http.StatusServiceUnavailable && refusal.Status != http.StatusTooManyRequests {
		return false
	}
	if endpoint.Availability.Swapping() {
		// It takes nothing until it has the model, and then this request at once.
		return true
	}
	until := time.Now().Add(max(retryAfter(refusal.Header), minUnavailableWait))
	if t.line == nil {
		t.ticket.Decline(endpoint.URLString, until)
		return true
	}
	// One that says so without having waited would be asked again without a pause, unless it was
	// told to give the request back.
	if !keepsTurn(refusal) || waited < minUnavailableWait && !t.recalled() {
		t.ticket.DeclineLine(endpoint.URLString, until)
	}
	return true
}
