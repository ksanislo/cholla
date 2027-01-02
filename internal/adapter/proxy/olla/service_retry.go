package olla

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// ProxyRequestToEndpointsWithRetry proxies the request with retry logic for connection failures
func (s *Service) ProxyRequestToEndpointsWithRetry(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoints []*domain.Endpoint, stats *ports.RequestStats, rlog logger.StyledLogger) error {
	s.IncrementRequests()

	// Use context logger if available
	ctxLogger := middleware.GetLogger(ctx)
	if ctxLogger != nil {
		ctxLogger.Debug("Olla proxy request started",
			"method", r.Method,
			"url", r.URL.String(),
			"endpoint_count", len(endpoints))
	} else {
		rlog.Debug("proxy request started", "method", r.Method, "url", r.URL.String())
	}

	if len(endpoints) == 0 {
		if ctxLogger != nil {
			ctxLogger.Error("No healthy endpoints available for request")
		} else {
			rlog.Error("no healthy endpoints available")
		}
		s.RecordFailure(ctx, nil, stats.Model, time.Since(stats.StartTime), common.ErrNoHealthyEndpoints)
		return common.ErrNoHealthyEndpoints
	}

	// Define the proxy function for a single endpoint
	proxyFunc := func(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoint *domain.Endpoint, stats *ports.RequestStats) error {
		return s.proxyToSingleEndpoint(ctx, w, r, endpoint, stats, rlog)
	}

	// Use the shared retry handler
	return s.retryHandler.ExecuteWithRetry(ctx, w, r, endpoints, s.Selector, stats, proxyFunc)
}

// proxyToSingleEndpoint handles proxying to a single endpoint with Olla's optimizations
func (s *Service) proxyToSingleEndpoint(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoint *domain.Endpoint, stats *ports.RequestStats, rlog logger.StyledLogger) error {
	stats.EndpointName = endpoint.Name

	// The model actually dispatched to this endpoint, resolved from the alias
	// map up front so every RecordSuccess/RecordFailure call below (including
	// the failure paths ahead of the alias body rewrite) records model-level
	// stats under the backend model name, not whatever alias the client sent.
	resolvedModel := core.ResolvedModelName(ctx, endpoint, stats.Model)

	// Snapshot config once for this request so all reads below are coherent even
	// if UpdateConfig races concurrently.
	cfg := s.configuration.Load()

	// Check circuit breaker first. attempt is the probe correlation token when
	// this call was admitted as a half-open probe (0 when the circuit was
	// closed); it is threaded through to the recorder calls below so a late
	// result from a superseded probe can't clobber the replacement's state.
	cb := s.GetCircuitBreaker(endpoint.Name)
	var attempt int64
	if cb != nil {
		var open bool
		open, attempt = breakerOpen(cb, endpoint)
		if open {
			rlog.Warn("Circuit breaker is open for endpoint", "endpoint", endpoint.Name)
			// Wrap the typed sentinel so ExecuteWithRetry can recognise this as
			// failover-eligible via errors.Is without falling into the generic
			// connection-error path (which would demote persisted health).
			err := fmt.Errorf("%w: endpoint %s", core.ErrCircuitBreakerOpen, endpoint.Name)
			s.RecordFailure(ctx, endpoint, resolvedModel, time.Since(stats.StartTime), err)
			return err
		}
	}

	// Build target URL using common function that respects preserve_path
	targetURL := common.BuildTargetURL(r, endpoint, cfg.GetProxyPrefix())
	stats.TargetUrl = targetURL.String()

	// Log request dispatch after target URL is computed
	ctxLogger := middleware.GetLogger(ctx)
	if ctxLogger != nil {
		ctxLogger.Info("Request dispatching",
			"endpoint", endpoint.Name,
			"target", stats.TargetUrl,
			"model", stats.Model)
	} else {
		rlog.Info("Request dispatching", "endpoint", endpoint.Name, "target", stats.TargetUrl, "model", stats.Model)
	}

	// Get endpoint-specific connection pool and transport
	pool := s.getOrCreateEndpointPool(endpoint.Name)
	if core.WaitsAtPeer(ctx, endpoint) {
		pool = s.poolForWaiting(endpoint.Name)
	}
	transport := pool.transport

	// Rewrite model name in request body if this is an alias-resolved request
	core.RewriteModelForAlias(ctx, r, endpoint)

	// log at DEBUG when a model alias rewrite occurred so operators can correlate
	// the alias name the client sent with the actual model dispatched to the backend
	if resolvedModel != stats.Model {
		rlog.Debug("Model alias rewritten for backend",
			"alias", stats.Model,
			"actual_model", resolvedModel,
			"endpoint", endpoint.Name)
	}

	proxyReq, err := s.prepareProxyRequest(ctx, r, targetURL, endpoint, stats)
	if err != nil {
		if cb != nil {
			cb.RecordFailure(attempt)
		}
		s.RecordFailure(ctx, endpoint, resolvedModel, time.Since(stats.StartTime), err)
		return fmt.Errorf("failed to create proxy request: %w", err)
	}

	if err = stillAllowed(ctx, endpoint, cb, attempt); err != nil {
		return err
	}

	proxyReq, reuse := core.TraceConnReuse(proxyReq, endpoint.Peer)

	rlog.Debug("making round-trip request", "target", targetURL.String())
	backendStart := time.Now()
	resp, err := transport.RoundTrip(proxyReq)
	stats.BackendResponseMs = time.Since(backendStart).Milliseconds()

	if err != nil {
		err = reuse.Classify(err)
		if core.IsConnectionError(err) && !core.IsStaleConnError(err) {
			// Idle connections to a host that has just been lost are most likely dead too.
			transport.CloseIdleConnections()
		}
		return s.handleRoundTripError(ctx, cb, attempt, backendStart, endpoint, resolvedModel, stats, cfg, rlog, err)
	}
	defer resp.Body.Close()

	// Record success with circuit breaker
	if cb != nil {
		cb.RecordSuccess(attempt)
	}

	rlog.Debug("round-trip success", "status", resp.StatusCode)

	if refusal := s.retryHandler.Declined(resp, endpoint); refusal != nil {
		if !core.OnlyWaited(refusal) {
			s.RecordUpstreamError(ctx, endpoint, resolvedModel, resp.StatusCode, time.Since(stats.StartTime), 0)
		}
		return refusal
	}
	core.NotePeerQueue(ctx, stats, resp, endpoint)

	core.SetResponseHeaders(w, stats, endpoint)
	core.SetStickySessionHeaders(w, r)
	core.SetModelChoiceHeaders(w, r, endpoint)

	// Copy response headers, stripping any sensitive headers the upstream may reflect
	core.CopyResponseHeaders(w.Header(), resp.Header, endpoint)

	w.WriteHeader(resp.StatusCode)

	// Stream the response through with Olla's optimizations
	rlog.Debug("starting response stream")
	streamStart := time.Now()
	stats.FirstDataMs = time.Since(stats.StartTime).Milliseconds()

	buffer, poolErr := s.bufferPool.Get()
	if poolErr != nil {
		s.RecordFailure(ctx, endpoint, resolvedModel, time.Since(stats.StartTime), poolErr)
		return fmt.Errorf("olla: stream buffer unavailable: %w", poolErr)
	}
	defer s.bufferPool.Put(buffer)

	// Separate client and upstream contexts for proper cancellation handling
	upstreamCtx := ctx
	if resp != nil && resp.Request != nil {
		upstreamCtx = resp.Request.Context()
	}

	// Stream with Olla's optimized streaming
	// Use r.Context() for client context and upstreamCtx for upstream context
	core.WatchAnswer(ctx, resp, endpoint)
	firstData := core.WatchFirstData(resp, stats.StartTime)
	bytesWritten, lastChunk, streamErr := s.streamResponse(r.Context(), upstreamCtx, w, resp, *buffer, rlog)
	stats.StreamingMs = time.Since(streamStart).Milliseconds()
	firstData.Note(stats)
	stats.TotalBytes = bytesWritten

	if err := s.settleAfterStream(ctx, resp, endpoint, resolvedModel, stats, int64(bytesWritten), streamErr, cfg, rlog); err != nil {
		return err
	}

	// Stats update
	stats.EndTime = time.Now()
	stats.Latency = stats.EndTime.Sub(stats.StartTime).Milliseconds()
	stats.TotalBytes = bytesWritten

	// Extract metrics from response if available
	core.ExtractProviderMetrics(ctx, s.MetricsExtractor, lastChunk, endpoint, stats, rlog, "Olla")

	// Log detailed completion metrics at Debug level
	logFields := []any{
		"endpoint", endpoint.Name,
		"latency_ms", stats.Latency,
		"processing_ms", stats.RequestProcessingMs,
		"backend_ms", stats.BackendResponseMs,
		"first_data_ms", stats.FirstDataMs,
		"streaming_ms", stats.StreamingMs,
		"selection_ms", stats.SelectionMs,
		"header_ms", stats.HeaderProcessingMs,
		"total_bytes", stats.TotalBytes,
		"bytes_formatted", middleware.FormatBytes(int64(stats.TotalBytes)),
		"status", resp.StatusCode,
	}

	// Add provider metrics if available
	if stats.ProviderMetrics != nil {
		logFields = core.AppendProviderMetricsToLog(logFields, stats.ProviderMetrics)
	}

	if ctxLogger != nil {
		logFields = append(logFields, "request_id", middleware.GetRequestID(ctx))
		ctxLogger.Debug("Olla proxy metrics", logFields...)
	}

	return nil
}

// ProxyRequestWithRetry is an alias for ProxyRequestToEndpointsWithRetry
func (s *Service) ProxyRequestWithRetry(ctx context.Context, w http.ResponseWriter, r *http.Request, stats *ports.RequestStats, rlog logger.StyledLogger) error {
	endpoints, err := s.DiscoveryService.GetHealthyEndpoints(ctx)
	if err != nil {
		return err
	}
	return s.ProxyRequestToEndpointsWithRetry(ctx, w, r, endpoints, stats, rlog)
}

// noteChatFailure tells the sticky wrapper that endpoint failed the chat, so the next
// turn goes elsewhere if another host can serve it. engine_crashed never reaches here:
// the caller does not note it (see mayRunElsewhere in proxy/core/unavailable.go).
func (s *Service) noteChatFailure(ctx context.Context, endpoint *domain.Endpoint) {
	if notifier, ok := s.Selector.(domain.FailureNotifier); ok {
		notifier.NoteFailure(ctx, endpoint)
	}
}

// settleAfterStream records stats and notes chat failures after the response stream ends.
// It returns an error when the stream failed in a way the caller must report.
func (s *Service) settleAfterStream(ctx context.Context, resp *http.Response, endpoint *domain.Endpoint, resolvedModel string, stats *ports.RequestStats, bytesWritten int64, streamErr error, cfg *Configuration, rlog logger.StyledLogger) error {
	if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
		if core.IsClientAbort(ctx, streamErr) {
			rlog.Debug("client aborted during streaming", "error", streamErr)
			return common.MakeUserFriendlyError(streamErr, time.Since(stats.StartTime), "streaming", cfg.GetResponseTimeout())
		}
		rlog.Error("streaming failed", "error", streamErr)
		s.RecordFailure(ctx, endpoint, resolvedModel, time.Since(stats.StartTime), streamErr)
		// A connection that broke before any of the answer's text reached the client
		// is a failure: the next turn of this chat should go elsewhere.
		if bytesWritten == 0 {
			s.noteChatFailure(ctx, endpoint)
			s.failureTracker.noteFailure(ctx, endpoint, streamErr.Error(), s.logWarn)
		}
		return common.MakeUserFriendlyError(streamErr, time.Since(stats.StartTime), "streaming", cfg.GetResponseTimeout())
	}

	// The response is relayed whatever its status, but a backend 5xx is still a
	// failed request as far as the stats are concerned.
	duration := time.Since(stats.StartTime)
	if resp.StatusCode >= http.StatusInternalServerError {
		s.RecordUpstreamError(ctx, endpoint, resolvedModel, resp.StatusCode, duration, bytesWritten)
		// A 5xx that Cholla passes on is a failure: the next turn of this chat
		// should go elsewhere if another host can serve it.
		s.noteChatFailure(ctx, endpoint)
		errText := "HTTP " + http.StatusText(resp.StatusCode)
		s.failureTracker.noteFailure(ctx, endpoint, errText, s.logWarn)
	} else {
		s.RecordSuccess(endpoint, resolvedModel, duration.Milliseconds(), bytesWritten)
		s.failureTracker.noteSuccess(endpoint)
		s.PublishEvent(core.ProxyEvent{
			Type:      core.EventTypeProxySuccess,
			RequestID: stats.RequestID,
			Endpoint:  endpoint.Name,
			Duration:  duration,
			Metadata: core.ProxyEventMetadata{
				BytesSent:  bytesWritten,
				StatusCode: resp.StatusCode,
				Model:      stats.Model,
			},
		})
	}
	return nil
}

// logWarn is a helper for the failure tracker to log warnings.
func (s *Service) logWarn(msg string, args ...any) {
	s.Logger.Warn(msg, args...)
}

// stillAllowed is core.StillAllowed. It ends the breaker's probe when the answer is no, since
// nobody would report on it.
func stillAllowed(ctx context.Context, endpoint *domain.Endpoint, cb *circuitBreaker, attempt int64) error {
	err := core.StillAllowed(ctx, endpoint)
	if err != nil && cb != nil && attempt != 0 {
		cb.Abandon(attempt)
	}
	return err
}

// breakerOpen asks the breaker whether it blocks requests to endpoint. Failures from an outage
// that is over do not count: a health check has already tried the endpoint, and a single
// request sent to try it again would hold up all others until it is answered.
func breakerOpen(cb *circuitBreaker, endpoint *domain.Endpoint) (open bool, attempt int64) {
	if endpoint.Availability.RecoveredSince(time.Unix(0, cb.LastFailureNanos())) {
		cb.Reset()
	}
	return cb.IsOpen(HalfOpenStaleness)
}

// handleRoundTripError settles the breaker and stats for a failed round trip
// and returns the user-facing error. A client cancel says nothing about the
// backend: it releases any half-open probe slot and records no failure.
// Classification happens before MakeUserFriendlyError wraps err.
func (s *Service) handleRoundTripError(ctx context.Context, cb *circuitBreaker, attempt int64, began time.Time, endpoint *domain.Endpoint, resolvedModel string, stats *ports.RequestStats, cfg *Configuration, rlog logger.StyledLogger, err error) error {
	if core.IsClientAbort(ctx, err) {
		if cb != nil {
			cb.Abandon(attempt)
		}
		rlog.Debug("client aborted before first byte", "error", err)
		return common.MakeUserFriendlyError(err, time.Since(stats.StartTime), "backend", cfg.GetResponseTimeout())
	}
	if cb != nil {
		// An EOF on a reused connection is the backend's idle-timeout race, not
		// a fault: like a client abort it must not count toward opening the
		// breaker, only release any half-open probe slot. The same goes for what an
		// outage cost that has ended since.
		if core.IsStaleConnError(err) || endpoint.Availability.RecoveredSince(began) {
			cb.Abandon(attempt)
		} else {
			cb.RecordFailure(attempt)
		}
	}
	// Don't log as error if it's a connection failure - the retry handler will handle it
	if core.IsConnectionError(err) {
		rlog.Debug("round-trip connection failed", "error", err)
	} else {
		rlog.Error("round-trip failed", "error", err)
	}
	duration := time.Since(stats.StartTime)
	s.RecordFailure(ctx, endpoint, resolvedModel, duration, err)
	return common.MakeUserFriendlyError(err, duration, "backend", cfg.GetResponseTimeout())
}
