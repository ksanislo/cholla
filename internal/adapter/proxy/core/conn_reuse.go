package core

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"github.com/thushan/olla/internal/adapter/proxy/common"
)

// StaleConnError marks an io.EOF that arrived on a pooled (reused) connection.
//
// A healthy keep-alive backend (uvicorn closes idle connections after 5s) can
// close the socket in the same instant Olla writes a POST on it. Go's transport
// never retries a written non-replayable request, so the caller sees io.EOF.
// That is a race with the backend's idle timer, not evidence the backend went
// away, so the request still fails over but the endpoint must not be demoted
// or charged to its circuit breaker. An EOF on a fresh connection is not
// wrapped: there the backend really did drop us.
type StaleConnError struct {
	Err error
}

func (e *StaleConnError) Error() string { return e.Err.Error() }
func (e *StaleConnError) Unwrap() error { return e.Err }

// IsStaleConnError reports whether err is an EOF on a reused connection, or another break
// that says nothing about the endpoint's health.
func IsStaleConnError(err error) bool {
	if notSent, ok := errors.AsType[*common.NotSentError](err); ok && notSent.Midway {
		return true
	}
	var sce *StaleConnError
	return errors.As(err, &sce)
}

// ConnReuseTrace records whether the connection that carried the latest
// attempt of an outbound request came from the idle pool, and how far the
// request got in any of them.
type ConnReuseTrace struct {
	body      *watchedSend // nil when it cannot tell whether a host may have begun
	reused    atomic.Bool
	connected atomic.Bool
	tlsFailed atomic.Bool
}

// TraceConnReuse attaches one ClientTrace to req. GotConnInfo fires once per
// transport-internal attempt, so after a transparent Go retry the flag reflects
// the connection that actually produced the final error.
//
// needsAll says that the receiver begins nothing before it has the whole body, as another
// Olla does.
func TraceConnReuse(req *http.Request, needsAll bool) (*http.Request, *ConnReuseTrace) {
	t := &ConnReuseTrace{}
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			t.connected.Store(true)
			t.reused.Store(info.Reused)
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				t.tlsFailed.Store(true)
			}
		},
	}
	if needsAll && req.Body != nil && req.ContentLength > 0 {
		t.body = watchSend(req)
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), t
}

// serverClosedIdleText is net/http's errServerClosedIdle. It is unexported and
// carries no sentinel, so the text is the only handle. Go raises it when the
// backend's idle close lands after the pooled connection was taken but before
// the request was written: the same keep-alive race as a reused-connection EOF.
const serverClosedIdleText = "http: server closed idle connection"

// isStaleReuseSignal reports whether err is one of the two shapes the idle
// race takes on a reused connection.
func isStaleReuseSignal(err error) bool {
	return errors.Is(err, io.EOF) || strings.Contains(err.Error(), serverClosedIdleText)
}

// Classify tags a round-trip error as a StaleConnError when it is an EOF (or
// net/http's "server closed idle connection") on a reused connection. Any
// other error is returned untouched, but for a NotSentError around it when
// that is certain.
func (t *ConnReuseTrace) Classify(err error) error {
	err = t.classifyReuse(err)
	switch broken := IsConnectionError(err); {
	case err == nil:
		return nil
	case !t.connected.Load() && (broken || t.tlsFailed.Load()):
		return &common.NotSentError{Err: err}
	case broken && t.body != nil && t.body.stop():
		return &common.NotSentError{Err: err, Midway: true}
	}
	return err
}

func (t *ConnReuseTrace) classifyReuse(err error) error {
	if err == nil || !t.reused.Load() || IsStaleConnError(err) || !isStaleReuseSignal(err) {
		return err
	}
	return &StaleConnError{Err: err}
}
