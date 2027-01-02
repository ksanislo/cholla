package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// ErrPeerUnserved means another Olla refused a request without giving it to any host.
var ErrPeerUnserved = errors.New("peer has no endpoint for the request")

// ErrLostAtPeer means that the connection broke while a request waited at another Olla.
var ErrLostAtPeer = errors.New("the connection to another Olla was lost while the request waited there, and an endpoint may have begun it")

// IsPeerUnserved reports whether a peer marked its answer as never having reached a host.
// Without the mark an error may come from a host that did run the request.
func IsPeerUnserved(resp *http.Response, endpoint *domain.Endpoint) bool {
	return endpoint.Peer && resp.StatusCode >= http.StatusBadRequest && resp.Header.Get(constants.HeaderXOllaUnserved) != ""
}

// maxRefusalBody is plenty for an error message.
const maxRefusalBody = 64 << 10

// RefusalError is an endpoint's answer that it did not start the request. It is what the
// client gets if nothing else can serve the request.
type RefusalError struct {
	// Cause is why the endpoint did not, ErrPeerUnserved if nil.
	Cause    error
	Header   http.Header
	Endpoint string
	Body     []byte
	Status   int
}

// NewPeerRefusal reads the answer, for which IsPeerUnserved must hold.
func NewPeerRefusal(resp *http.Response, endpoint *domain.Endpoint) *RefusalError {
	refusal := &RefusalError{Endpoint: endpoint.Name, Status: resp.StatusCode, Header: resp.Header}
	// Half a message is worse than none; the status says enough.
	if body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody+1)); err == nil && len(body) <= maxRefusalBody {
		refusal.Body = body
	}
	return refusal
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("%v: %s answered %d", e.Unwrap(), e.Endpoint, e.Status)
}

func (e *RefusalError) Unwrap() error {
	if e.Cause != nil {
		return e.Cause
	}
	return ErrPeerUnserved
}

// FromHost reports whether the answer is that of one of Olla's own hosts, not a peer's.
func (e *RefusalError) FromHost() bool { return !errors.Is(e, ErrPeerUnserved) }

// keepsTurn reports whether a peer gave the request back only because it had waited there
// for as long as it was asked to.
func keepsTurn(refusal *RefusalError) bool {
	return !refusal.FromHost() && refusal.Header.Get(constants.HeaderXOllaUnserved) == constants.UnservedWaiting
}

// OnlyWaited reports whether err ends a wait at a peer without any fault.
func OnlyWaited(err error) bool {
	refusal, ok := errors.AsType[*RefusalError](err)
	return ok && keepsTurn(refusal)
}

// lineMargin is for the way to a peer and back, after the longest wait there.
const lineMargin = 2 * time.Second

// WaitsAtPeer reports whether the request first waits at endpoint for a place. At a peer that
// lets one wait, the same context goes with the request to its hosts, where it does not.
func WaitsAtPeer(ctx context.Context, endpoint *domain.Endpoint) bool {
	_, waits := domain.PeerWaitFrom(ctx)
	return waits && endpoint.Peer
}

// MakeWaiting changes transport into one for requests that first wait at a peer.
func MakeWaiting(transport *http.Transport) {
	transport.ResponseHeaderTimeout = headerTimeoutWithWait(transport.ResponseHeaderTimeout)
	// A connection that the peer closes just as it is used again would look like one lost
	// during the wait, after which the request must not be sent again.
	transport.DisableKeepAlives = true
}

// headerTimeoutWithWait is the limit for the wait for a peer's headers when the request may
// first wait there for a place. 0 is no limit.
func headerTimeoutWithWait(limit time.Duration) time.Duration {
	if limit <= 0 {
		return limit
	}
	return limit + domain.PeerWaitLongest
}

// NotePeerQueue adds the time that the request waited at a peer to that spent waiting here.
func NotePeerQueue(ctx context.Context, stats *ports.RequestStats, resp *http.Response, endpoint *domain.Endpoint) {
	if !endpoint.Peer {
		return
	}
	waited, err := time.ParseDuration(resp.Header.Get(constants.HeaderXOllaQueueTime))
	if err != nil || waited <= 0 {
		return
	}
	waited = min(waited, time.Duration(stats.BackendResponseMs)*time.Millisecond)
	stats.QueueMs += waited.Milliseconds()
	domain.RequestProgressFrom(ctx).NoteQueued(waited)
}

// isRefusal reports whether err says that an endpoint did not start the request.
func isRefusal(err error) bool {
	for _, cause := range []error{ErrPeerUnserved, ErrUnavailable, ErrNotStarted, ErrNoSuchModel, ErrWontSwitch, ErrTooLong} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

// moreUseful picks which of two failures to report when several endpoints refuse. One that
// is only busy has the model, which says more than another's "no such model".
func moreUseful(kept, latest error) error {
	refusal, ok := errors.AsType[*RefusalError](kept)
	if !ok {
		return latest
	}
	if errors.Is(latest, ErrNoSuchModel) || refusal.Status == http.StatusTooManyRequests || (errors.Is(kept, ErrUnavailable) && !errors.Is(latest, ErrUnavailable)) {
		return kept
	}
	return latest
}

// finalCause picks what to report once nothing is left to try. A peer's answer says more
// than that another host could not be reached. Not when one may have run the request: the
// answer would read as if it had not.
func finalCause(lastErr, refusal error, stats *ports.RequestStats) error {
	if refusal != nil && (stats == nil || !stats.Attempted || isRefusal(lastErr)) {
		return refusal
	}
	return lastErr
}

// noteAttempt records that a backend may have received the request, unless err proves
// that this attempt did not get that far.
//
// resent is whether there was a try before the one that err is about, of which it proves
// nothing.
func noteAttempt(stats *ports.RequestStats, err error, resent bool) {
	if stats != nil && (resent || !neverReachedBackend(err)) {
		stats.Attempted = true
	}
}

// countTries counts how often the transport sends a request made with the returned context.
// Go's resends one with an idempotency key by itself when a connection breaks, and reports
// only how the last try ended.
func countTries(ctx context.Context, h http.Header) (context.Context, *atomic.Int32) {
	tries := new(atomic.Int32)
	if !hasIdempotencyKey(h) {
		return ctx, tries
	}
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) { tries.Add(1) }}), tries
}

func hasIdempotencyKey(h http.Header) bool {
	// The same two headers net/http looks at; an empty one counts there too.
	_, standard := h["Idempotency-Key"]
	_, prefixed := h["X-Idempotency-Key"]
	return standard || prefixed
}

// neverReachedBackend reports whether err proves that no backend got the request.
func neverReachedBackend(err error) bool {
	if errors.Is(err, ErrCircuitBreakerOpen) || errors.Is(err, ErrEndpointRemoved) || isRefusal(err) || errors.Is(err, common.ErrDialTimeout) {
		return true
	}
	if _, ok := errors.AsType[*common.NotSentError](err); ok {
		return true
	}
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}
