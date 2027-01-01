package security

/*
				Olla Security Adapter - Size Limit Validator
	SizeValidator enforces request size limits for headers and body content.
 	It checks these limits early in the middleware chain to avoid wasting resources
 	on oversized requests.

	Thread-safe by design as it maintains no internal mutable state.
*/

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util"
)

const (
	DefaultProtocol = "HTTP/1.1"

	// minHeaderSize floors a configured max_header_size so a small misconfigured
	// value can't cripple every request's headers. Mirrors the floor
	// services.minMaxHeaderBytes applies to the stdlib http.Server layer.
	minHeaderSize = 4096

	// UnusedBodyLimit is how much body a request may bring to a route that has no use for
	// one, such as the health check, which answers without a key.
	UnusedBodyLimit = 8 << 10
)

type SizeValidator struct {
	logger        logger.StyledLogger
	metrics       ports.SecurityMetricsService
	rejectLog     *logger.Throttle
	maxBodySize   int64
	maxHeaderSize int64
}

func NewSizeValidator(limits config.ServerRequestLimits, metrics ports.SecurityMetricsService, log logger.StyledLogger) *SizeValidator {
	sv := &SizeValidator{
		maxBodySize:   limits.MaxBodySize,
		maxHeaderSize: effectiveMaxHeaderSize(limits.MaxHeaderSize),
		metrics:       metrics,
		logger:        log,
	}
	// Oversized requests can be sent at wire speed, so the WARN is sampled per
	// client IP; the violation counters still see every rejection.
	sv.rejectLog = logger.NewRejectThrottle(log, "Request rejected", "size_limit", "client_kind", nil)
	return sv
}

// Flush writes any pending rejection summary. The validator has no goroutines to
// stop, so shutdown only needs this to report the tail of a flood.
func (sv *SizeValidator) Flush() {
	sv.rejectLog.Flush()
}

// effectiveMaxHeaderSize derives the enforced header cap from the configured
// max_header_size. A zero or negative value is "unset", not "disabled" - it
// falls back to http.DefaultMaxHeaderBytes (1 MiB), matching the stdlib
// http.Server fallback in services.maxHeaderBytesFromConfig so the app-level
// policy check and the listener-level hard cap agree by default. A small
// positive value is floored at minHeaderSize so a misconfiguration can't
// reject every legitimate request.
func effectiveMaxHeaderSize(configured int64) int64 {
	if configured <= 0 {
		return http.DefaultMaxHeaderBytes
	}
	if configured < minHeaderSize {
		return minHeaderSize
	}
	return configured
}

func (sv *SizeValidator) Name() string {
	return "size_limit"
}

// Validate checks the request against configured size constraints.
// Returns a SecurityResult indicating whether the request is allowed.
func (sv *SizeValidator) Validate(ctx context.Context, req ports.SecurityRequest) (ports.SecurityResult, error) {
	if err := sv.validateHeaderSize(req); err != nil {
		return ports.SecurityResult{
			Allowed: false,
			Reason:  fmt.Sprintf("Request headers too large: %v", err),
		}, nil
	}

	if err := sv.validateBodySize(req); err != nil {
		return ports.SecurityResult{
			Allowed: false,
			Reason:  fmt.Sprintf("Request body too large: %v", err),
		}, nil
	}

	return ports.SecurityResult{
		Allowed: true,
	}, nil
}

// validateHeaderSize estimates total header size, including field names and values.
// Returns an error if the combined size exceeds the configured max.
func (sv *SizeValidator) validateHeaderSize(req ports.SecurityRequest) error {
	totalSize := estimateHeaderSize(req.Headers, req.Method, req.Endpoint, DefaultProtocol) // assume HTTP/1.1
	if totalSize > sv.maxHeaderSize {
		return fmt.Errorf("header size %d exceeds limit %d", totalSize, sv.maxHeaderSize)
	}
	return nil
}

// validateBodySize checks the request body size against the configured limit.
func (sv *SizeValidator) validateBodySize(req ports.SecurityRequest) error {
	if sv.maxBodySize <= 0 {
		return nil
	}

	if req.BodySize > sv.maxBodySize {
		return fmt.Errorf("content-length %d exceeds limit %d", req.BodySize, sv.maxBodySize)
	}

	return nil
}

// CreateMiddleware enforces the size limits on streaming (proxy) routes, capping the body
// with MaxBytesReader rather than buffering it. reject writes the rejection for routes whose
// clients expect a specific error format (see RejectFunc); nil keeps the plain-text default.
func (sv *SizeValidator) CreateMiddleware(reject RejectFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := ports.SecurityRequest{
				Endpoint:   r.URL.Path,
				Method:     r.Method,
				BodySize:   r.ContentLength,
				HeaderSize: estimateHeaderSize(r.Header, r.Method, r.URL.RequestURI(), r.Proto),
				Headers:    r.Header,
			}

			result, err := sv.Validate(r.Context(), req)
			if err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
				return
			}

			if !result.Allowed {
				sv.recordViolation(r, req, result)

				if r.ContentLength > sv.maxBodySize {
					writeReject(w, r, reject, http.StatusRequestEntityTooLarge, "Request body too large")
				} else {
					writeReject(w, r, reject, http.StatusRequestHeaderFieldsTooLarge, "Request headers too large")
				}
				return
			}

			if sv.maxBodySize > 0 {
				r.Body = http.MaxBytesReader(w, r.Body, sv.maxBodySize)
			}

			next.ServeHTTP(w, r)
		})
	}
}

// CreateNonProxyMiddleware is for routes that have no use for a body (status, health, stats,
// listings). It refuses one over UnusedBodyLimit, or over max_body_size if that is less.
//
// Their handlers never read the body, so MaxBytesReader alone would not notice a chunked one
// that is too long. It is therefore read here, and put back in case a handler does look at it.
//
// Proxy routes must NOT use this middleware: they stream large bodies legitimately.
// Use CreateMiddleware for those paths.
func (sv *SizeValidator) CreateNonProxyMiddleware(reject RejectFunc) func(http.Handler) http.Handler {
	return sv.bufferingMiddleware(reject, UnusedBodyLimit, true)
}

// CreateCappedNonProxyMiddleware is for translator routes, whose handler buffers the whole
// body anyway: an oversized chunked body becomes a counted 413 instead of a failed read later
// on. Their handler enforces a smaller limit of its own, drainCap, so a chunked body is cut
// off at min(max_body_size, drainCap). Content-Length requests are checked against
// max_body_size only; drainCap <= 0 means no extra cap.
func (sv *SizeValidator) CreateCappedNonProxyMiddleware(reject RejectFunc, drainCap int64) func(http.Handler) http.Handler {
	return sv.bufferingMiddleware(reject, drainCap, false)
}

// bufferingMiddleware reads chunked bodies up to drainCap. unused is set for routes that have no
// use for a body, where the cap holds for one of a known length as well.
func (sv *SizeValidator) bufferingMiddleware(reject RejectFunc, drainCap int64, unused bool) func(http.Handler) http.Handler {
	chunkedLimit := sv.maxBodySize
	if drainCap > 0 && (chunkedLimit <= 0 || drainCap < chunkedLimit) {
		chunkedLimit = drainCap
	}
	knownLimit := sv.maxBodySize
	if unused {
		knownLimit = chunkedLimit
	}
	refuse := writeReject
	if unused {
		refuse = func(w http.ResponseWriter, r *http.Request, reject RejectFunc, status int, message string) {
			answerReject(w, r, reject, status, message)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := ports.SecurityRequest{
				Endpoint:   r.URL.Path,
				Method:     r.Method,
				BodySize:   r.ContentLength,
				HeaderSize: estimateHeaderSize(r.Header, r.Method, r.URL.RequestURI(), r.Proto),
				Headers:    r.Header,
			}

			result, err := sv.Validate(r.Context(), req)
			if err != nil {
				http.Error(w, "Internal server error", http.StatusInternalServerError)
				return
			}

			tooLong := knownLimit > 0 && r.ContentLength > knownLimit
			if tooLong && result.Allowed {
				result = ports.SecurityResult{Reason: fmt.Sprintf("Request body too large: content-length %d exceeds limit %d", r.ContentLength, knownLimit)}
			}
			if !result.Allowed {
				sv.recordViolation(r, req, result)

				if tooLong {
					refuse(w, r, reject, http.StatusRequestEntityTooLarge, "Request body too large")
				} else {
					refuse(w, r, reject, http.StatusRequestHeaderFieldsTooLarge, "Request headers too large")
				}
				return
			}

			// A chunked body has to be read to know whether it is too long.
			if chunkedLimit > 0 && r.ContentLength < 0 && r.Body != nil {
				limited := http.MaxBytesReader(w, r.Body, chunkedLimit)
				buf, readErr := io.ReadAll(limited)
				if readErr != nil {
					// Treat chunked overflow identically to known-Content-Length overflow so
					// security metrics capture both paths. Report size as limit+1 — the actual
					// byte count is unknown for chunked transfers, but limit+1 conveys "exceeded".
					overflowReq := ports.SecurityRequest{
						Endpoint:   r.URL.Path,
						Method:     r.Method,
						BodySize:   chunkedLimit + 1,
						HeaderSize: req.HeaderSize,
						Headers:    r.Header,
					}
					overflowResult := ports.SecurityResult{
						Allowed: false,
						Reason:  fmt.Sprintf("Request body too large: chunked body exceeds limit %d", chunkedLimit),
					}
					sv.recordViolation(r, overflowReq, overflowResult)
					refuse(w, r, reject, http.StatusRequestEntityTooLarge, "Request body too large")
					return
				}
				// Restore the buffered body so downstream handlers that do read it
				// still get the content.
				r.Body = io.NopCloser(bytes.NewReader(buf))
			}

			next.ServeHTTP(w, r)
		})
	}
}

// recordViolation emits a security violation metric. Factored out so both
// CreateMiddleware and CreateNonProxyMiddleware share the same reporting path
// without duplicating the metric-construction logic.
func (sv *SizeValidator) recordViolation(r *http.Request, req ports.SecurityRequest, result ports.SecurityResult) {
	clientIP := util.GetClientIP(r, false, nil)

	// Body and header rejections sample separately, so a client that trips one does not
	// hide the diagnostic for the other.
	kind, size := "body", req.BodySize
	if strings.Contains(result.Reason, "headers too large") {
		kind, size = "headers", req.HeaderSize
	}

	if sv.metrics != nil {
		violationType := constants.ViolationSizeLimit

		violation := ports.SecurityViolation{
			ClientID:      clientIP,
			ViolationType: violationType,
			Endpoint:      r.URL.Path,
			Size:          size,
			Timestamp:     time.Now(),
		}
		_ = sv.metrics.RecordViolation(r.Context(), violation)
	}

	if !sv.rejectLog.Allow(clientIP + "|" + kind) {
		return
	}
	sv.logger.Warn("Request rejected",
		"reason", result.Reason,
		"method", r.Method,
		"path", r.URL.Path,
		"remote_addr", r.RemoteAddr)
}

func estimateHeaderSize(headers http.Header, method, uri, proto string) int64 {
	var totalSize int64

	for name, values := range headers {
		totalSize += int64(len(name))
		for _, value := range values {
			totalSize += int64(len(value))
		}
		totalSize += int64(len(values) * 4) // header overhead
	}

	totalSize += int64(len(method) + len(uri) + len(proto) + 4) // request line

	return totalSize
}
