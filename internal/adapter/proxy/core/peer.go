package core

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// ErrPeerUnserved means another Olla refused a request without giving it to any host.
var ErrPeerUnserved = errors.New("peer has no host for the request")

// IsPeerUnserved reports whether a peer marked its answer as never having reached a host.
// Without the mark an error may come from a host that did run the request.
func IsPeerUnserved(resp *http.Response, endpoint *domain.Endpoint) bool {
	return endpoint.Peer && resp.StatusCode >= http.StatusBadRequest && resp.Header.Get(constants.HeaderXOllaUnserved) != ""
}

// maxRefusalBody is plenty for an error message.
const maxRefusalBody = 64 << 10

// PeerRefusalError is a peer's answer that it gave the request to no host. It is an
// ErrPeerUnserved, and is what the client gets if nothing else can serve the request.
type PeerRefusalError struct {
	Header   http.Header
	Endpoint string
	Body     []byte
	Status   int
}

// NewPeerRefusal reads the answer, for which IsPeerUnserved must hold.
func NewPeerRefusal(resp *http.Response, endpoint *domain.Endpoint) *PeerRefusalError {
	refusal := &PeerRefusalError{Endpoint: endpoint.Name, Status: resp.StatusCode, Header: resp.Header}
	// Half a message is worse than none; the status says enough.
	if body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody+1)); err == nil && len(body) <= maxRefusalBody {
		refusal.Body = body
	}
	return refusal
}

func (e *PeerRefusalError) Error() string {
	return fmt.Sprintf("%v: %s answered %d", ErrPeerUnserved, e.Endpoint, e.Status)
}

func (e *PeerRefusalError) Unwrap() error { return ErrPeerUnserved }

// moreUseful picks which of two failures to report when several peers refuse. One that is
// only busy has the model, which says more than another's "no such model".
func moreUseful(kept, latest error) error {
	if refusal, ok := errors.AsType[*PeerRefusalError](kept); ok && refusal.Status == http.StatusTooManyRequests {
		return kept
	}
	return latest
}

// finalCause picks what to report once nothing is left to try. A peer's answer says more
// than that another host could not be reached. Not when one may have run the request: the
// answer would read as if it had not.
func finalCause(lastErr, refusal error, stats *ports.RequestStats) error {
	if refusal != nil && (stats == nil || !stats.Attempted || errors.Is(lastErr, ErrPeerUnserved)) {
		return refusal
	}
	return lastErr
}

// noteAttempt records that a backend may have received the request, unless err proves
// that this attempt did not get that far.
//
// Go's transport resends a request with an idempotency key by itself when a connection
// breaks, and reports only how the last try ended. That proves nothing about the first.
func noteAttempt(stats *ports.RequestStats, r *http.Request, err error) {
	resent := hasIdempotencyKey(r.Header) && !errors.Is(err, ErrCircuitBreakerOpen)
	if stats != nil && (resent || !neverReachedBackend(err)) {
		stats.Attempted = true
	}
}

func hasIdempotencyKey(h http.Header) bool {
	// The same two headers net/http looks at; an empty one counts there too.
	_, standard := h["Idempotency-Key"]
	_, prefixed := h["X-Idempotency-Key"]
	return standard || prefixed
}

// neverReachedBackend reports whether err proves that no backend got the request.
func neverReachedBackend(err error) bool {
	if errors.Is(err, ErrCircuitBreakerOpen) || errors.Is(err, ErrPeerUnserved) || errors.Is(err, common.ErrDialTimeout) {
		return true
	}
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}
