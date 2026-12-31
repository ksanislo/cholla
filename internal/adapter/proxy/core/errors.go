package core

import (
	"context"
	"errors"

	"github.com/thushan/olla/internal/core/domain"
)

// ErrCircuitBreakerOpen signals that a per-endpoint circuit breaker rejected
// the attempt before any network I/O. ExecuteWithRetry treats it as
// failover-eligible but must NOT route it through the connection-error path,
// which would 1-strike-demote the endpoint's persisted health: a breaker-open
// rejection reflects the breaker's accumulated state, not a fresh connectivity
// failure, so demoting here would double-count and corrupt health tracking.
var ErrCircuitBreakerOpen = errors.New("circuit breaker open")

// ErrUpstreamServerError marks a request the backend answered with a 5xx. It is
// only carried on the proxy error event for stats; the response itself is
// relayed to the client as-is.
var ErrUpstreamServerError = errors.New("upstream returned a server error")

// ErrEndpointRemoved means that the configuration has changed since the request came in, and
// that it may no longer go to the endpoint. Nothing was sent.
var ErrEndpointRemoved = errors.New("endpoint is no longer there for this request")

// StillAllowed returns an error if the request in ctx must not go to endpoint because of a
// change of the configuration. The engines ask right before they send, once the credential is
// in the request: removals are final, so if nothing is wrong now the credential is right.
func StillAllowed(ctx context.Context, endpoint *domain.Endpoint) error {
	if domain.ClientFrom(ctx).Removed() {
		return domain.ErrClientRemoved()
	}
	if !domain.MayUse(ctx, endpoint) {
		return ErrEndpointRemoved
	}
	return nil
}
