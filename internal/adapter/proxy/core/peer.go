package core

import (
	"errors"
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

// noteAttempt records that a backend may have received the request, unless err proves
// that this attempt did not get that far.
func noteAttempt(stats *ports.RequestStats, err error) {
	if stats != nil && !neverReachedBackend(err) {
		stats.Attempted = true
	}
}

// neverReachedBackend reports whether err proves that no backend got the request.
func neverReachedBackend(err error) bool {
	if errors.Is(err, ErrCircuitBreakerOpen) || errors.Is(err, ErrPeerUnserved) || errors.Is(err, common.ErrDialTimeout) {
		return true
	}
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}
