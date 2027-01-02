package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// RetryHandler manages connection failure recovery and endpoint failover
type RetryHandler struct {
	logger           logger.StyledLogger
	discoveryService ports.DiscoveryService
	recalls          *http.Client // asks peers for waiting requests back
	noLoadRight      sync.Map     // when each key without the right to load was last warned about
	policy           proxyconfig.RetryPolicy
	failureTracker   *FailureTracker
	selector         domain.EndpointSelector
}

// RetryOption customises a RetryHandler at construction.
type RetryOption func(*RetryHandler)

// WithRetryPolicy sets the failover policy. Without it the handler fails over
// to every eligible endpoint once and replays any method after a connection failure.
func WithRetryPolicy(p proxyconfig.RetryPolicy) RetryOption {
	return func(h *RetryHandler) { h.policy = p }
}

// NewRetryHandler creates a new retry handler
func NewRetryHandler(discoveryService ports.DiscoveryService, logger logger.StyledLogger, opts ...RetryOption) *RetryHandler {
	h := &RetryHandler{
		discoveryService: discoveryService,
		logger:           logger,
		recalls:          newRecallClient(),
		failureTracker:   NewFailureTracker(),
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// WithSelector sets the endpoint selector for failure tracking.
func WithSelector(selector domain.EndpointSelector) RetryOption {
	return func(h *RetryHandler) { h.selector = selector }
}

// maxAttempts is the per-request attempt budget for the given candidate count.
func (h *RetryHandler) maxAttempts(candidates int) int {
	switch {
	case h.policy.Disabled:
		return 1
	case h.policy.MaxAttempts > 0:
		return min(candidates, h.policy.MaxAttempts)
	default:
		return candidates
	}
}

// ProxyFunc defines the signature for endpoint proxy implementations
type ProxyFunc func(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoint *domain.Endpoint, stats *ports.RequestStats) error

// ResponseStartedWriter wraps http.ResponseWriter and records whether any response
// bytes or status codes have been sent to the client. Retry logic uses this to gate
// retry decisions: once the client has received data, retrying a non-idempotent
// request would send duplicate content or charge twice on metered APIs. It is also
// the correct "has this response been committed" signal for callers upstream of
// retry (e.g. handler_proxy.go's handleProxyError) - Header().Set does not commit
// anything, only WriteHeader/Write do, so a Content-Type-presence check is not a
// reliable substitute.
//
// A flush is also a commit: streaming code can in principle reach a bare Flush()
// (via http.NewResponseController) without a prior Write on this wrapper - bytes
// already buffered by the underlying writer would then reach the client while
// started stays false. Flush/FlushError guard against that by marking started
// before delegating, so the signal holds regardless of call order.
type ResponseStartedWriter struct {
	http.ResponseWriter
	// onStart, unless nil, is called when the response starts.
	onStart func()
	started bool
	status  int
}

// NewResponseStartedWriter wraps w so callers can observe whether a response has
// been committed via Started().
func NewResponseStartedWriter(w http.ResponseWriter) *ResponseStartedWriter {
	return &ResponseStartedWriter{ResponseWriter: w}
}

func (rw *ResponseStartedWriter) start() {
	rw.started = true
	if rw.onStart != nil {
		rw.onStart()
		rw.onStart = nil
	}
}

func (rw *ResponseStartedWriter) WriteHeader(code int) {
	rw.start()
	// 1xx interim responses are not the final status the client sees.
	if rw.status == 0 && code >= http.StatusOK {
		rw.status = code
	}
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *ResponseStartedWriter) Write(b []byte) (int, error) {
	rw.start()
	if rw.status == 0 {
		rw.status = http.StatusOK
	}
	return rw.ResponseWriter.Write(b)
}

// Started reports whether a status code or body bytes have been committed to the
// client yet.
func (rw *ResponseStartedWriter) Started() bool {
	return rw.started
}

// Status is the final status code sent to the client: 0 until a response is committed,
// and 200 when body bytes were written without an explicit WriteHeader.
func (rw *ResponseStartedWriter) Status() int {
	return rw.status
}

// Unwrap exposes the underlying ResponseWriter so http.NewResponseController can
// discover optional interfaces (Flush, Hijack, SetDeadline, etc.) via the chain.
// Without this, the wrapper hides the underlying flusher and SSE streams stall.
func (rw *ResponseStartedWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// FlushError marks the response as started and flushes the underlying writer,
// mirroring http.ResponseController's FlushError semantics. It returns
// http.ErrNotSupported if nothing in the underlying chain supports flushing,
// rather than panicking or swallowing the failure.
//
// started is set before the flush is attempted: a flush pushes any buffered
// bytes to the client immediately, so the commit has already happened by the
// time this call is made, even if the underlying flush itself then fails.
func (rw *ResponseStartedWriter) FlushError() error {
	wasStarted, wasStatus := rw.started, rw.status
	rw.started = true
	// A bare flush commits an implicit 200, same as a body write.
	if rw.status == 0 {
		rw.status = http.StatusOK
	}

	rc := http.NewResponseController(rw.ResponseWriter)
	if err := rc.Flush(); err != nil {
		// ErrNotSupported means nothing in the chain could flush at all, so
		// nothing was committed - restore the prior state. Any other error
		// (dead connection, etc.) may have partially written bytes before
		// failing, so started stays true.
		if errors.Is(err, http.ErrNotSupported) {
			rw.started, rw.status = wasStarted, wasStatus
		}
		return err
	}
	return nil
}

// Flush satisfies the plain http.Flusher interface for callers that still
// type-assert for it directly. Like http.Flusher.Flush, it is best-effort and
// discards any error - use FlushError to observe failures.
func (rw *ResponseStartedWriter) Flush() {
	_ = rw.FlushError()
}

// isIdempotent reports whether the HTTP method is safe to replay on another endpoint
// after a connection failure. GET, HEAD and OPTIONS are defined as idempotent by
// RFC 9110; POST, PATCH and DELETE are not. Replaying them risks double-billing or
// duplicate side effects if the first backend already read and acted on the request.
func isIdempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// ExecuteWithRetry attempts request delivery with automatic failover on connection errors.
// Retry is always suppressed once any part of the response has reached the client,
// whatever the method: a second endpoint's reply would be appended to the first's
// partial output. The attempt budget and whether non-idempotent methods may be
// replayed after a connection failure come from the handler's RetryPolicy.
func (h *RetryHandler) ExecuteWithRetry(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	endpoints []*domain.Endpoint,
	selector domain.EndpointSelector,
	stats *ports.RequestStats,
	proxyFunc ProxyFunc,
) error {
	if len(endpoints) == 0 {
		return errors.New("no endpoints available")
	}

	// Work with a copy to avoid modifying the original slice
	availableEndpoints := make([]*domain.Endpoint, len(endpoints))
	copy(availableEndpoints, endpoints)

	// Preserve request body for potential retries
	bodyBytes, err := h.preserveRequestBody(r)
	if err != nil {
		return err
	}

	// Wrap the writer so we can detect when bytes have been committed to the client.
	tracker := NewResponseStartedWriter(w)

	var lastErr error
	maxRetries := h.maxAttempts(len(endpoints))
	// attemptCount is the retry budget: only attempts that reached a backend count.
	// iteration counts every pass, so the body is re-armed after any earlier one.
	attemptCount, iteration := 0, 0
	// Tracked separately from lastErr because lastErr only ever reflects the
	// final attempt: if earlier endpoints failed with real connection errors
	// and the final one was CB-open, lastErr alone would mislabel the whole
	// exhaustion as "circuit breaker open" and hide the network failures.
	var cbOpenCount, connErrCount int
	var refusal error // from an endpoint that did not take the request
	// lost is set once a host at a peer has taken the connection with it, and stays set: nothing
	// of the answer has reached the client by then, and the request may have begun there all the
	// same, which is what the client is told if nothing else serves it.
	var lost error
	declined := declinedEndpoints{deadline: time.Now().Add(h.policy.UnavailableWait)}
	turn := newTurn(ctx, r, selector, bodyBytes)
	defer turn.leave()
	availableEndpoints = h.fitting(ctx, availableEndpoints, requestedModel(stats), r, bodyBytes)
	turn.measure(ctx, h, availableEndpoints, requestedModel(stats), bodyBytes)

	for {
		availableEndpoints = turn.accepting(ctx, availableEndpoints, requestedModel(stats))
		if len(availableEndpoints) == 0 && lastErr == nil {
			return &ExhaustedError{err: ErrEndpointsPaused}
		}
		if attemptCount >= maxRetries || len(availableEndpoints) == 0 {
			again := declined.retry(ctx)
			if len(again) == 0 {
				break
			}
			// Those attempts were turned away at the door, so they get a new budget.
			availableEndpoints, maxRetries = again, attemptCount+h.maxAttempts(len(again))
			continue
		}
		if err = h.checkContextCancellation(ctx); err != nil {
			return err
		}

		h.resetRequestBodyForRetry(r, bodyBytes, iteration)
		iteration++

		aheadCtx, ahead := offerLoadAhead(ctx, r)
		place, placeErr := turn.take(aheadCtx, availableEndpoints, stats)
		h.loadAhead(ctx, r, selector, ahead, proxyFunc)
		if placeErr != nil {
			return lostAtPeer(lost, turn.ended(placeErr, refusal))
		}
		endpoint := place.Endpoint

		attemptCount++
		started := time.Now()
		earlierErr := lastErr
		lastErr = h.executeProxyAttempt(ctx, tracker, r, place, stats, proxyFunc)

		if left, cause, ok := h.afterNoContact(tracker, availableEndpoints, endpoint, lastErr, earlierErr, &cbOpenCount); ok {
			// The endpoint was never contacted, so this does not spend the attempt budget:
			// with retry disabled or a small max_attempts a healthy peer must still be
			// reachable. The loop still terminates because the endpoint leaves the list.
			attemptCount--
			availableEndpoints, lastErr = left, cause
			continue
		}

		noteActivity(endpoint, r, tracker.Status(), started, lastErr)
		if lastErr == nil {
			return nil
		}

		// The client walking away can surface as a connection error (a cancel
		// racing a transport EOF keeps the EOF in the chain). That says nothing
		// about the backend, so neither demote it nor fail over for a client
		// that has gone.
		if IsClientAbort(ctx, lastErr) {
			return lastErr
		}

		// Once the response has started we cannot safely retry, whatever the
		// method. The client would receive a partial response from this
		// endpoint followed by a fresh one from the next, causing corruption or
		// double-billing. Return the error and let the caller decide.
		if tracker.started {
			h.logger.Debug("skipping retry: response already started",
				"method", r.Method,
				"endpoint", endpoint.Name)
			return lastErr
		}

		// The endpoint itself is fine, so it keeps its health.
		if isRefusal(lastErr) {
			refusal = moreUseful(refusal, lastErr)
			var refunded int
			availableEndpoints, refunded = h.afterRefusal(ctx, &turn, &declined, availableEndpoints, endpoint, requestedModel(stats), lastErr)
			attemptCount -= refunded
			continue
		}

		if !IsConnectionError(lastErr) {
			// Non-connection error warrants immediate failure
			return lostAtPeer(lost, lastErr)
		}
		connErrCount++

		var refunded int
		var lostLink error
		availableEndpoints, refunded, err, lostLink = h.afterConnectionFailure(ctx, r, &turn, endpoint, started, lastErr, attemptCount, availableEndpoints, maxRetries)
		lost = keepLost(lost, lostLink)
		if err != nil {
			return err
		}
		attemptCount -= refunded
	}

	lastErr = finalCause(lastErr, refusal, stats)
	return lostAtPeer(lost, h.exhausted(h.buildFinalError(availableEndpoints, maxRetries, lastErr, cbOpenCount, connErrCount), attemptCount))
}

// afterNoContact deals with an attempt that ended before anything was sent, and returns the
// endpoints left and what now counts as the last error. ok is false for any other attempt.
func (h *RetryHandler) afterNoContact(w *ResponseStartedWriter, available []*domain.Endpoint, endpoint *domain.Endpoint, cause, earlier error, cbOpenCount *int) (left []*domain.Endpoint, last error, ok bool) {
	switch {
	case w.started: // whatever the error says
	case errors.Is(cause, ErrEndpointRemoved):
		h.logger.Debug("Endpoint is no longer there for this request, trying another", "endpoint", endpoint.Name)
		// By URL, since another one may have its name now.
		return slices.DeleteFunc(available, func(e *domain.Endpoint) bool { return e.URLString == endpoint.URLString }), earlier, true
	case errors.Is(cause, ErrCircuitBreakerOpen):
		*cbOpenCount++
		// Unlike a connection error it must NOT demote the endpoint's persisted health: the
		// breaker already reflects accumulated failure state, and the proxy engine owns
		// demotion for genuine connectivity failures.
		h.logger.Debug("circuit breaker open, failing over to next endpoint",
			"endpoint", endpoint.Name, "remaining_endpoints", len(available)-1)
		return h.removeFailedEndpoint(available, endpoint), cause, true
	}
	return available, cause, false
}

// keepLost says what stands of a line lost at a peer. Every host of Olla's own hands back nil,
// and a failure at one of them says nothing against a peer whose line already broke.
func keepLost(lost, here error) error {
	if here != nil {
		return here
	}
	return lost
}

// lostAtPeer picks what to answer once the loop is done. A host at a peer may have begun the
// request, which says more than anything that happened after it, and the caller must not send
// the request elsewhere on that account.
func lostAtPeer(lost, cause error) error {
	if lost != nil {
		return lost
	}
	return cause
}

// exhausted marks err as one after which other endpoints may still be tried, unless the
// policy allows no more attempts.
func (h *RetryHandler) exhausted(err error, attempts int) error {
	if h.policy.Disabled || (h.policy.MaxAttempts > 0 && attempts >= h.policy.MaxAttempts) {
		return err
	}
	return &ExhaustedError{err: err}
}

// afterConnectionFailure demotes the endpoint that could not be reached and returns those
// left for the request and the attempts that did not count, or what to answer when the
// request must not be sent again. lost is set when a host at a peer may have begun the
// request although nothing of the answer came.
func (h *RetryHandler) afterConnectionFailure(ctx context.Context, r *http.Request, turn *turn, endpoint *domain.Endpoint, began time.Time, cause error,
	attempt int, available []*domain.Endpoint, maxRetries int,
) (left []*domain.Endpoint, refunded int, final error, lost error) {
	// The connection genuinely failed, so the endpoint is still demoted, but
	// the request may already have been read and acted on by that backend.
	// With non_idempotent off, a POST/PATCH/DELETE is not replayed elsewhere.
	// An EOF on a reused pooled connection is the keep-alive idle race, not a
	// dead backend: fail over below but leave the endpoint's health alone. So
	// is a port that is closed while the backend loads a model for Olla, and a request that
	// was lost in an outage which is over.
	stale := IsStaleConnError(cause) || endpoint.Availability.Swapping() || endpoint.Availability.RecoveredSince(began)

	if turn.line != nil && !neverReachedBackend(cause) {
		// Whether a host there had begun cannot be told, and the longer the wait the likelier
		// it is that connections break for a reason of their own.
		if !stale {
			h.logger.Warn("Connection lost while the request waited at a peer, marking it as unhealthy", "endpoint", endpoint.Name, "error", cause)
			h.markEndpointUnhealthy(ctx, endpoint)
		}
		lost = fmt.Errorf("%w: %w", ErrLostAtPeer, cause)
		// The client has nothing of the answer, and only a request that generates waits in a
		// peer's line, which has no side effects: that a host there may have begun it is no
		// reason to give up. So it goes to another host, once each, as it would to one of
		// Olla's own. What policy says of a POST is kept.
		if h.policy.NoNonIdempotent && !isIdempotent(r.Method) {
			h.logger.Debug("Connection lost at a peer, and a POST is not replayed",
				"endpoint", endpoint.Name, "error", cause, "retry", "skipped: proxy.retry.non_idempotent is off")
			return available, 0, lost, lost
		}
		h.logger.Debug("Connection lost at a peer, trying another host", "endpoint", endpoint.Name, "error", cause)
		return h.removeFailedEndpoint(available, endpoint), 0, nil, lost
	}

	if h.policy.NoNonIdempotent && !isIdempotent(r.Method) {
		if stale {
			h.logger.Debug("Connection lost for a reason that is no longer true, not demoting",
				"endpoint", endpoint.Name,
				"error", cause,
				"retry", "skipped: non-idempotent method and proxy.retry.non_idempotent is off",
				"method", r.Method)
			return available, 0, cause, nil
		}
		h.logger.Warn("Connection failed to endpoint, marking as unhealthy",
			"endpoint", endpoint.Name,
			"error", cause,
			"attempt", attempt,
			"retry", "skipped: non-idempotent method and proxy.retry.non_idempotent is off",
			"method", r.Method)
		h.markEndpointUnhealthy(ctx, endpoint)
		return available, 0, cause, nil
	}

	if turn.queues && endpoint.Availability.Swapping() {
		// The queue keeps the request until the endpoint has loaded its model.
		return available, 1, nil, nil
	}
	if stale {
		h.logger.Debug("Connection lost for a reason that is no longer true, failing over without demotion",
			"endpoint", endpoint.Name,
			"error", cause,
			"attempt", attempt)
		return h.removeFailedEndpoint(available, endpoint), 0, nil, nil
	}

	return h.handleConnectionFailure(ctx, endpoint, cause, attempt, available, maxRetries), 0, nil, nil
}

func requestedModel(stats *ports.RequestStats) string {
	if stats == nil {
		return ""
	}
	return stats.Model
}

// preserveRequestBody reads and preserves request body for potential retries
func (h *RetryHandler) preserveRequestBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}

	if buffered, ok := r.Body.(*BufferedBody); ok {
		if b, unread := buffered.Unread(); unread {
			SetReplayableBody(r, b)
			return b, nil
		}
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		// An oversized chunked body is a client rejection the handler answers with 413 and
		// samples; an ERROR here would write one line per request.
		if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
			h.logger.Error("Failed to read request body for retry preservation", "error", err)
		}
		return nil, fmt.Errorf("failed to read request body: %w", err)
	}

	if err := r.Body.Close(); err != nil {
		h.logger.Warn("Failed to close original request body", "error", err)
	}

	// Recreate the body for the first attempt
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	SetReplayableBody(r, bodyBytes)
	return bodyBytes, nil
}

// BufferedBody is a request body already held in memory. The retry handler reuses
// its bytes instead of reading them into a second copy.
type BufferedBody struct {
	*bytes.Reader
	io.Closer
	b []byte
}

// NewBufferedBody wraps b, which must not be modified afterwards. Closing it closes
// the body b was read from.
func NewBufferedBody(b []byte, orig io.Closer) *BufferedBody {
	return &BufferedBody{Reader: bytes.NewReader(b), Closer: orig, b: b}
}

// Unread returns the bytes if nothing has consumed any of them yet.
func (bb *BufferedBody) Unread() ([]byte, bool) {
	return bb.b, bb.Len() == len(bb.b)
}

// SetReplayableBody gives r the length of b, its body, and a GetBody over it (a new reader
// on the same slice, no copy). PassBody copies both onto the outbound request.
func SetReplayableBody(r *http.Request, b []byte) {
	r.ContentLength = int64(len(b))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
}

// PassBody tells the outbound request about the body it was created with, which is r's.
func PassBody(out, r *http.Request) {
	// NewRequest only knows these for stdlib reader types. Without GetBody the transport
	// cannot replay a POST it failed to write on a stale connection.
	out.GetBody = r.GetBody
	// Without the length the body goes out chunked, and a simple backend that only reads
	// Content-Length sees none at all.
	out.ContentLength = r.ContentLength
	if r.ContentLength == 0 && out.Body != nil {
		out.Body, out.GetBody = http.NoBody, nil // 0 with any other body means unknown
	}
}

// checkContextCancellation verifies if the context has been cancelled
func (h *RetryHandler) checkContextCancellation(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("request cancelled: %w", ctx.Err())
	default:
		return nil
	}
}

// resetRequestBodyForRetry recreates request body for retry attempts
func (h *RetryHandler) resetRequestBodyForRetry(r *http.Request, bodyBytes []byte, attemptCount int) {
	if bodyBytes != nil && attemptCount > 0 {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		// A previous endpoint's alias rewrite may have replaced GetBody and the length.
		SetReplayableBody(r, bodyBytes)
	}
}

// afterRefusal returns the endpoints left to try, and the attempts that did not count.
func (h *RetryHandler) afterRefusal(ctx context.Context, turn *turn, declined *declinedEndpoints, endpoints []*domain.Endpoint,
	endpoint *domain.Endpoint, model string, err error,
) (left []*domain.Endpoint, refunded int) {
	if errors.Is(err, ErrTooLong) {
		return roomier(ctx, h.removeFailedEndpoint(endpoints, endpoint), model, err), 0
	}
	if errors.Is(err, ErrWontSwitch) {
		h.logger.Debug("Endpoint does not switch models for a request, failing over", "endpoint", endpoint.Name)
		return upNow(h.removeFailedEndpoint(endpoints, endpoint)), 0
	}
	if turn.decline(endpoint, err) {
		// Turned away at the door, so it costs no attempt and may ask again later.
		h.logger.Debug("Endpoint did not take the request, waiting for a place again",
			"error", err, "endpoint", endpoint.Name)
		return endpoints, 1
	}
	declined.add(endpoint, err)
	h.logger.Debug("Endpoint did not take the request, failing over",
		"error", err,
		"endpoint", endpoint.Name,
		"remaining_endpoints", len(endpoints)-1)
	return h.removeFailedEndpoint(endpoints, endpoint), 0
}

// executeProxyAttempt executes a single proxy attempt and then gives its place back
func (h *RetryHandler) executeProxyAttempt(ctx context.Context, w *ResponseStartedWriter, r *http.Request,
	place *domain.Place, stats *ports.RequestStats, proxyFunc ProxyFunc) error {

	defer place.Release()

	if err := StillAllowed(ctx, place.Endpoint); err != nil {
		place.Refused()
		return err
	}
	if !domain.MayLoad(ctx, place.Endpoint, ResolvedModelName(ctx, place.Endpoint, requestedModel(stats))) {
		place.Refused()
		return h.checkContextCancellation(ctx)
	}
	if place.Line != nil {
		ctx = domain.WithPeerWait(ctx, *place.Line)
		r = r.WithContext(domain.WithPeerWait(r.Context(), *place.Line))
	}
	w.onStart = place.Began
	defer func() { w.onStart = nil }()
	ctx, tries := countTries(ctx, r.Header)

	pickLoaded(ctx, place.Endpoint)
	progress := domain.RequestProgressFrom(ctx)
	progress.Attempt(place.Endpoint, ResolvedModelName(ctx, place.Endpoint, requestedModel(stats)))
	if rank, told := constants.ToldRank(ctx, place.Endpoint); told && place.Endpoint.IsSaguaro() {
		progress.SendsRank(domain.NewSentRank(place.Endpoint, domain.ClientFrom(ctx), rank))
	}
	if place.Line != nil {
		progress.JoinLine()
		// A peer that has not given it back by then runs it, and an answer in one piece may
		// take long to show.
		begun := time.AfterFunc(place.Line.Longest+lineMargin, func() {
			place.Began()
			progress.LeaveLine()
		})
		defer begun.Stop()
	}
	gaveUp, err := h.sendOrGiveUp(ctx, w, r, place, stats, proxyFunc)
	noteAttempt(stats, err, tries.Load() > 1)
	if err != nil && !w.Started() {
		place.Refused()
	}
	if gaveUp || OnlyWaited(err) || place.InLine() && !w.Started() && IsClientAbort(ctx, err) {
		// Most likely no host had it, and one that had says so at the peer.
		domain.RequestProgressFrom(ctx).TakeBack()
	}
	noteLoad(ctx, place.Endpoint, requestedModel(stats), err)
	return err
}

// sendOrGiveUp sends the request. One that still waits at a peer when this Olla shuts down is
// answered at once, like those that wait here. One that gets a place here is asked back.
func (h *RetryHandler) sendOrGiveUp(ctx context.Context, w *ResponseStartedWriter, r *http.Request,
	place *domain.Place, stats *ports.RequestStats, proxyFunc ProxyFunc) (gaveUp bool, err error) {

	if place.Closing == nil {
		return false, proxyFunc(ctx, w, r, place.Endpoint, stats)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var over atomic.Bool
	stop := context.AfterFunc(place.Closing, func() {
		if place.GiveUp() {
			over.Store(true)
			cancel()
		}
	})
	defer stop()
	if place.Recall != nil {
		go h.answerRecalls(ctx, r, place)
	}
	if err = proxyFunc(ctx, w, r, place.Endpoint, stats); err != nil && over.Load() && !w.Started() {
		return true, context.Cause(place.Closing)
	}
	return false, err
}

// NoteChatFailure tells the sticky wrapper that endpoint failed the chat, so the next turn
// goes elsewhere if another host can serve it. Also logs repeated failures across chats.
func (h *RetryHandler) NoteChatFailure(ctx context.Context, endpoint *domain.Endpoint, errorText string) {
	if endpoint == nil || h.selector == nil {
		return
	}
	// Rule 6: a peer is not left out as a whole for a failure of one of its hosts.
	if endpoint.Peer {
		return
	}
	if notifier, ok := h.selector.(domain.FailureNotifier); ok {
		notifier.NoteFailure(ctx, endpoint)
	}
	h.failureTracker.NoteFailure(ctx, endpoint, errorText, h.logger.Warn)
}

// NoteChatSuccess tells the failure tracker that a request succeeded on an endpoint.
func (h *RetryHandler) NoteChatSuccess(endpoint *domain.Endpoint) {
	if endpoint == nil {
		return
	}
	h.failureTracker.NoteSuccess(endpoint)
}

// handleConnectionFailure processes connection failures and manages endpoint removal.
//
// This is one of two layers of failure protection, and it fires first: a
// single connection-refused error demotes the endpoint to offline right here
// (see markEndpointUnhealthy), on the very first attempt, well before the
// proxy engine's own per-endpoint circuit breaker (olla/service.go's
// circuitBreaker, threshold 5) could accumulate enough failures to open.
// That's intentional layering, not redundancy: connection-refused means the
// backend process is down/unreachable, which request-path health demotion
// (backed by the health checker's periodic re-probing) is the right tool
// for - retrying it further or waiting for a 5-failure threshold would just
// burn latency on a backend that health checks will keep confirming is
// down. In practice this means the circuit breaker rarely gets to open on
// connection-refused; it mostly governs the failure classes that don't
// trip this 1-strike path - hangs and response-header timeouts, where the
// backend is reachable but not answering. See olla/service.go's
// circuitBreaker.IsOpen for the other side of this split.
func (h *RetryHandler) handleConnectionFailure(ctx context.Context, endpoint *domain.Endpoint,
	err error, attemptCount int, availableEndpoints []*domain.Endpoint, maxRetries int) []*domain.Endpoint {

	h.logger.Warn("Connection failed to endpoint, marking as unhealthy",
		"endpoint", endpoint.Name,
		"error", err,
		"attempt", attemptCount,
		"remaining_endpoints", len(availableEndpoints)-1)

	h.markEndpointUnhealthy(ctx, endpoint)

	// Remove failed endpoint from available list
	updatedEndpoints := h.removeFailedEndpoint(availableEndpoints, endpoint)

	if len(updatedEndpoints) > 0 && attemptCount < maxRetries {
		h.logger.Info("Retrying request with different endpoint",
			"available_endpoints", len(updatedEndpoints),
			"attempts_remaining", maxRetries-attemptCount)
	}

	return updatedEndpoints
}

// removeFailedEndpoint removes the failed endpoint from the available list
func (h *RetryHandler) removeFailedEndpoint(endpoints []*domain.Endpoint, failedEndpoint *domain.Endpoint) []*domain.Endpoint {
	for i := range endpoints {
		if endpoints[i].Name == failedEndpoint.Name {
			// Remove element at index i by copying subsequent elements
			copy(endpoints[i:], endpoints[i+1:])
			return endpoints[:len(endpoints)-1]
		}
	}
	return endpoints
}

// buildFinalError constructs the appropriate error message for retry failure.
// cbOpenCount and connErrCount are tallied across every attempt, not just the
// last one - lastErr alone can't distinguish "every endpoint was CB-open"
// from "some failed on the network and the last one happened to be CB-open",
// and conflating the two hides genuine connectivity failures from operators.
func (h *RetryHandler) buildFinalError(availableEndpoints []*domain.Endpoint, maxRetries int, lastErr error, cbOpenCount, connErrCount int) error {
	if len(availableEndpoints) == 0 {
		switch {
		case isRefusal(lastErr):
			return fmt.Errorf("all endpoints unavailable: %w", lastErr)
		case cbOpenCount > 0 && connErrCount > 0:
			return fmt.Errorf("all endpoints unavailable (%d connection failure(s), %d circuit breaker open): %w",
				connErrCount, cbOpenCount, lastErr)
		case cbOpenCount > 0:
			// CB-open exhaustion is reachable here now (FR-2 removes endpoints
			// without demoting them); don't mislabel it a connection failure, which
			// would imply a network outage that never happened.
			return fmt.Errorf("all endpoints unavailable (circuit breaker open): %w", lastErr)
		default:
			return fmt.Errorf("all endpoints failed with connection errors: %w", lastErr)
		}
	}
	return fmt.Errorf("max attempts (%d) reached: %w", maxRetries, lastErr)
}

// IsClientAbort reports whether err is the client walking away (cancel or its
// own deadline) rather than anything the backend did. The request context is
// the source of truth: once it is done, whatever error the transport surfaced
// is a consequence of the hang-up. A context.Canceled in err alone is NOT
// enough: a cancel on an Olla-internal derived context (e.g. sherpa's
// combinedCtx) leaves the request context live and must not be silenced.
// Backend timeouts (response-header, dial) are transport net.Errors with a
// live request context and so still return false: they are the backend's fault
// and must keep counting against it.
func IsClientAbort(ctx context.Context, err error) bool {
	return err != nil && ctx != nil && ctx.Err() != nil
}

// IsConnectionError identifies transient network errors suitable for retry.
// Client-side context cancellations and deadline exceeded errors are NOT
// connection errors — the backend is not at fault and must not be penalised
// or failed-over with an already-expired context.
// A dial timeout only counts once marked common.ErrDialTimeout: raw, it cannot be
// told apart from the client's own deadline.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, common.ErrDialTimeout) {
		return true
	}

	// Short-circuit before the net.Error check: context.DeadlineExceeded's
	// concrete type (*url.Error wrapping it) satisfies net.Error (Timeout()==true),
	// which would falsely mark the endpoint unhealthy for a client timeout.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}

	// Only certain connection errors get this mark, and their text may hide what they were.
	if _, ok := errors.AsType[*common.NotSentError](err); ok {
		return true
	}

	// A stale-connection error must still fail over (without demotion, which
	// the retry handler decides separately); its text may not be an EOF.
	if IsStaleConnError(err) {
		return true
	}

	// A backend that closes the connection while RoundTrip is reading the
	// response is reported as io.EOF, often wrapped in a *url.Error. Treat it
	// as a transport failure so the request can fail over to another endpoint.
	if errors.Is(err, io.EOF) {
		return true
	}

	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}

	if syscallErr, ok := errors.AsType[syscall.Errno](err); ok {
		switch syscallErr {
		case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED:
			return true
		default:
			// Non-connection syscall errors
		}
	}

	return hasConnectionError(err)
}

// connectionErrors is a last-resort string fallback for errors that have lost
// their type information (e.g. plain errors.New from middleware or test stubs).
// Well-wrapped OS errors are already caught by the net.Error / syscall.Errno
// branches above, so this list covers only cases those branches cannot reach.
var connectionErrors = []string{
	"connection refused",     // syscall.ECONNREFUSED on non-unwrappable paths
	"connection reset",       // syscall.ECONNRESET on non-unwrappable paths
	"no such host",           // *net.DNSError without type chain
	"network is unreachable", // syscall.ENETUNREACH without type chain
	"no route to host",       // syscall.EHOSTUNREACH without type chain
	"i/o timeout",            // plain-string timeout errors; net.Error.Timeout() covers wrapped ones
	"connectex:",             // Windows dial error prefix; appears without net.Error wrapping on some paths
}

func hasConnectionError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())
	for _, pattern := range connectionErrors {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	return false
}

// markEndpointUnhealthy transitions endpoint to offline state with backoff calculation
func (h *RetryHandler) markEndpointUnhealthy(ctx context.Context, endpoint *domain.Endpoint) {
	if endpoint == nil {
		return
	}

	now := time.Now()

	// Work with copy to preserve original state
	endpointCopy := *endpoint
	endpointCopy.Status = domain.StatusOffline
	endpointCopy.ConsecutiveFailures++
	endpointCopy.LastChecked = now

	// Calculate proper exponential backoff multiplier
	// First failure: keep default interval from the endpoint but set multiplier to 2
	// Subsequent failures: apply exponential backoff
	var backoffInterval time.Duration

	if endpointCopy.BackoffMultiplier <= 1 {
		// First failure - use normal interval
		endpointCopy.BackoffMultiplier = 2
		backoffInterval = endpointCopy.CheckInterval
	} else {
		// Subsequent failures - apply current multiplier and calculate next
		backoffInterval = endpointCopy.CheckInterval * time.Duration(endpointCopy.BackoffMultiplier)

		// Calculate next multiplier for future failures
		endpointCopy.BackoffMultiplier *= 2
		if endpointCopy.BackoffMultiplier > constants.DefaultMaxBackoffMultiplier {
			endpointCopy.BackoffMultiplier = constants.DefaultMaxBackoffMultiplier
		}
	}

	if backoffInterval > constants.DefaultMaxBackoff {
		backoffInterval = constants.DefaultMaxBackoff
	}
	endpointCopy.NextCheckTime = now.Add(backoffInterval)

	// Persist status change via discovery service
	if errors.Is(h.updateEndpointStatus(ctx, &endpointCopy), domain.ErrOutdatedCheck) {
		return
	}
	h.logger.Warn("Marked endpoint as unhealthy due to connection failure",
		"endpoint", endpoint.Name,
		"consecutive_failures", endpointCopy.ConsecutiveFailures,
		"backoff_multiplier", endpointCopy.BackoffMultiplier,
		"next_check", endpointCopy.NextCheckTime.Format(time.RFC3339))
}

// updateEndpointStatus persists endpoint state changes
func (h *RetryHandler) updateEndpointStatus(ctx context.Context, endpoint *domain.Endpoint) error {
	err := h.discoveryService.UpdateEndpointStatus(ctx, endpoint)
	if err != nil {
		h.logger.Debug("Failed to update endpoint status in repository", "error", err)
	}
	return err
}
