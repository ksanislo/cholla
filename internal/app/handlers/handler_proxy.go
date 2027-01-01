package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/middleware"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util"
)

type proxyRequest struct {
	requestLogger logger.StyledLogger
	stats         *ports.RequestStats
	progress      *domain.RequestProgress // nil unless the request is recorded
	profile       *domain.RequestProfile
	endpointPaths map[string]string
	// rank is nil when rank routing is off, because 0 is a real rank.
	rank                     *domain.RequestRank
	clientIP                 string
	targetPath               string
	model                    string
	contentType              string
	method                   string
	path                     string
	query                    string
	userAgent                string
	translatorMode           constants.TranslatorMode
	translatorFallbackReason string
	// stickyOutcome, stickySource, and sessionID are populated after endpoint
	// selection so the routing outcome is visible in completed-request log lines.
	// sessionID must only appear at DEBUG because client-supplied IDs are user data.
	stickyOutcome string
	stickySource  string
	sessionID     string
	client        string // the client's name; empty without client keys
	// pausedWhy is what to say then, if not that every host is paused.
	pausedWhy string
	// refusal is a word for why Olla itself turned the request away, if it did.
	refusal       string
	contentLength int64
	// upstreamStatus is the HTTP status the client received for a request that reached the
	// proxy engine; 0 when unknown. Logged so a backend's own 4xx/5xx is visible per request.
	upstreamStatus int
	// hostsOff is set if the model is known, but only on hosts that do not answer.
	hostsOff bool
	// notForTask is set when a wildcard would have sent the unknown name to a chat model, but
	// the request is not a chat.
	notForTask bool
	// oldLists is set if all that is known of the hosts that were chosen is from before the start.
	oldLists bool
	// paused is set when only paused endpoints could have served the request.
	paused      bool
	hadError    bool
	isStreaming bool
	// abortStream is set when a backend failed after response bytes were committed;
	// the handler then drops the connection instead of finishing the body cleanly.
	abortStream bool
	// clientGone is set when the request context ended before the handler finished, so a
	// resulting proxy error is the client leaving rather than a backend failure.
	clientGone bool
}

// proxyHandler applies request inspection and session affinity before choosing
// endpoints across all configured providers.
func (a *Application) proxyHandler(w http.ResponseWriter, r *http.Request) {
	pr := a.initializeProxyRequest(r)

	ctx, r := a.setupRequestContext(r, pr.stats)
	if !a.admitClientPath(w, r) {
		return
	}

	a.analyzeRequest(ctx, r, pr)
	if !a.admitDepth(w, r, pr) || !a.admitQualityFloor(w, r, pr) {
		return
	}

	// Sticky session key must be computed after analyzeRequest so the model
	// name is available; inject into context before endpoint selection.
	// The outcome pointer is stored in context; the proxy engine reads it before WriteHeader.
	if a.Config.Proxy.StickySessions.Enabled {
		ctx, r, _ = a.injectStickyKey(ctx, r, a.stickyModelName(ctx, pr.model))
	}

	ctx, r, ok := a.injectRankFromBody(ctx, w, r, pr)
	if !ok {
		return
	}

	endpoints, err := a.getCompatibleEndpoints(ctx, pr)
	if err != nil {
		a.handleEndpointError(w, pr, err)
		return
	}

	a.dispatchToEndpoints(ctx, w, r, pr, endpoints, "")
}

// dispatchToEndpoints is the shared tail of proxyHandler and providerProxyHandler:
// forward to the proxy engine when endpoints were selected, or fail fast with the
// correct status when selection produced none. Consolidating this here means a
// routing rejection (#191) is honoured identically regardless of which route the
// request came in on, instead of each handler drifting its own empty-endpoint handling.
func (a *Application) dispatchToEndpoints(ctx context.Context, w http.ResponseWriter, r *http.Request, pr *proxyRequest, endpoints []*domain.Endpoint, providerType string) {
	if len(endpoints) == 0 {
		a.writeNoRoutableEndpoints(w, r, pr, providerType)
		return
	}
	if a.severalModels(ctx, pr, endpoints) {
		a.logRequestStart(pr, 0)
		a.logRequestRejected(pr, http.StatusBadRequest, noModelNamed)
		writeAPIError(w, pr.targetPath, http.StatusBadRequest, "model_required", noModelNamed)
		return
	}

	// Strip the route prefix before forwarding to the backend.
	// Without this, BuildTargetURL receives the full /olla/proxy/... path and
	// GetProxyPrefix() returns the "route_prefix" sentinel (a never-matching
	// default, not a real URL path), so its StripPrefix is a no-op.
	r.URL.Path = pr.targetPath

	a.logRequestStart(pr, len(endpoints))
	ctx, r = a.followRequest(ctx, r, pr)
	defer func() { a.finishRequest(ctx, pr) }()

	// Wrap w once so both the proxy engine and answerProxyError observe the same
	// commit signal. RetryHandler.ExecuteWithRetry wraps it again internally, which
	// is harmless: both trackers read the same underlying writes, and Unwrap() lets
	// http.NewResponseController chain through both layers to reach the real flusher.
	tracker := core.NewResponseStartedWriter(w)

	err := a.executeProxyRequest(ctx, tracker, r, endpoints, pr)

	// The error response is written first so the logged status is what the client actually
	// received (a 502 for a connection failure), not 0.
	if err != nil {
		if tracker.Started() {
			pr.abortStream = a.failMidStream(tracker, r, pr, err, isAnthropicMessagesPath(r.URL.Path), false)
		} else {
			if !pr.stats.Attempted {
				security.MarkUnserved(w, r)
			}
			a.answerProxyError(tracker, pr, err)
		}
	}
	pr.upstreamStatus = tracker.Status()
	pr.captureStickyOutcome(ctx, r)
	pr.clientGone = r.Context().Err() != nil
	a.logRequestResult(pr, err)

	if pr.abortStream {
		// Committed bytes cannot be retracted and returning normally would let
		// net/http end the chunked body cleanly, so the client would see a
		// truncated response as complete. ErrAbortHandler is net/http's contract
		// for dropping the connection without a terminator or a stack trace.
		panic(http.ErrAbortHandler)
	}
}

// writeNoRoutableEndpoints short-circuits a request when endpoint selection produced
// zero candidates, instead of letting it fall through to the proxy engine (which would
// either proxy to a compatible-but-wrong backend, or return a generic 502/404 that hides
// the actual routing verdict). A rejection routing decision takes priority: it carries
// the precise status code and reason (strict model_not_found gives 404). Without a
// decision we keep the historical per-route defaults.
func (a *Application) writeNoRoutableEndpoints(w http.ResponseWriter, r *http.Request, pr *proxyRequest, providerType string) {
	var decision *domain.ModelRoutingDecision
	if pr.profile != nil {
		decision = pr.profile.RoutingDecision
	}

	var status int
	var reason string

	switch {
	case decision != nil && decision.StatusCode >= http.StatusBadRequest:
		status = decision.StatusCode
		reason = decision.Reason
		pr.stats.RoutingDecision = decision
	case providerType != "":
		// no decision was recorded (e.g. modelRegistry unset), so preserve the
		// precise provider-route message rather than a vague generic one.
		status = http.StatusNotFound
		reason = fmt.Sprintf("No %s endpoints available", providerType)
	default:
		status = http.StatusServiceUnavailable
		reason = "no healthy endpoints available"
	}

	// Preserve normal request telemetry (client_ip, model, duration, routing fields)
	// even though we're short-circuiting before the proxy engine ever runs. Logged as
	// an explicit rejection rather than logRequestResult's "completed", so a fail-fast
	// 404/503 is never mistaken for a successful proxy in the logs (#191).
	a.logRequestStart(pr, 0)
	pr.captureStickyOutcome(r.Context(), r)
	a.logRequestRejected(pr, status, reason)
	a.noteRefused(r, pr, pr.stats.RoutingDecision)

	// Headers must be set before the answer, which sends them.
	a.setStickyResponseHeadersFromRequest(w, r)
	a.setRoutingDecisionHeaders(w, decision)
	security.MarkUnserved(w, r)
	if pr.paused || status == http.StatusServiceUnavailable {
		a.setUnavailableRetryAfter(r.Context(), w)
	}
	if pr.paused {
		writeAPIError(w, pr.targetPath, status, "", pr.pausedText())
		return
	}

	if err := qualityUnavailable(decision); err != nil {
		writeAPIError(w, pr.targetPath, status, reason, err.Error())
		return
	}
	if decision == nil || decision.StatusCode < http.StatusBadRequest {
		writeAPIError(w, pr.targetPath, status, "", reason)
		return
	}
	code, message := pr.unroutableError(status, reason)
	writeAPIError(w, pr.targetPath, status, code, message)
}

// setRoutingDecisionHeaders writes the X-Olla-Routing-* observability headers from
// a routing decision. Shared by writeNoRoutableEndpoints and the translation route's
// zero-endpoint rejection so a decision-aware rejection carries the same headers
// regardless of which route produced it (#191).
func (a *Application) setRoutingDecisionHeaders(w http.ResponseWriter, decision *domain.ModelRoutingDecision) {
	if decision == nil {
		return
	}
	w.Header().Set(constants.HeaderXOllaRoutingStrategy, decision.Strategy)
	w.Header().Set(constants.HeaderXOllaRoutingDecision, decision.Action)
	if decision.Reason != "" {
		w.Header().Set(constants.HeaderXOllaRoutingReason, decision.Reason)
	}
}

func (a *Application) initializeProxyRequest(r *http.Request) *proxyRequest {
	// get the requestID from the middleware context first
	requestID := middleware.GetRequestID(r.Context())

	// fallback to generating a new one otherwise
	if requestID == "" {
		requestID = util.GenerateRequestID()
	}

	stats := &ports.RequestStats{
		RequestID: requestID,
		StartTime: time.Now(),
	}

	var client string
	if c := domain.ClientFrom(r.Context()); c != nil {
		client = c.Name
	}

	return &proxyRequest{
		client:        client,
		stats:         stats,
		requestLogger: a.logger.WithRequestID(stats.RequestID),
		contentType:   r.Header.Get(constants.HeaderContentType),
		method:        r.Method,
		path:          r.URL.Path,
		query:         r.URL.RawQuery,
		contentLength: r.ContentLength,
		userAgent:     r.UserAgent(),
	}
}

func (a *Application) setupRequestContext(r *http.Request, stats *ports.RequestStats) (context.Context, *http.Request) {
	ctx := context.WithValue(r.Context(), constants.ContextRequestIdKey, stats.RequestID)
	ctx = context.WithValue(ctx, constants.ContextRequestTimeKey, stats.StartTime)
	return ctx, r.WithContext(ctx)
}

// modelCanonicaliser is implemented by registries that know which native name a bare
// Ollama model name resolves to.
type modelCanonicaliser interface {
	CanonicalModelName(name string) string
}

// canonicalModelName names the model a request resolves to, so "foo" and "foo:latest"
// share a stats row and a sticky key instead of splitting one conversation in two. It
// is for keys and labels only; the forwarded body keeps the client's spelling. A
// configured model alias is left alone because its own routing decides the target.
func (a *Application) canonicalModelName(ctx context.Context, name string) string {
	if name == "" {
		return name
	}
	canon, ok := a.modelRegistry.(modelCanonicaliser)
	if !ok {
		return name
	}
	if resolver := a.naming(ctx).resolver; resolver != nil && resolver.IsAlias(name) {
		return name
	}
	return canon.CanonicalModelName(name)
}

// stickyModelName keeps case variants of one alias on the same endpoint without
// changing the native model names used for backend requests or statistics.
func (a *Application) stickyModelName(ctx context.Context, name string) string {
	if resolver := a.naming(ctx).resolver; resolver != nil {
		if alias, ok := resolver.CanonicalAliasName(name); ok {
			return alias
		}
	}
	return a.canonicalModelName(ctx, name)
}

// withCanonicalAliasTargets records the native name of any alias target that is a bare
// Ollama name, so stats key on "all-minilm:latest" however the model was requested.
// The names themselves are untouched: the backend still receives the target as configured.
func (a *Application) withCanonicalAliasTargets(ctx context.Context, requested string, aliasTargets []string) context.Context {
	var targets map[string]string
	for _, target := range aliasTargets {
		if native := a.canonicalModelName(ctx, target); native != target {
			if targets == nil {
				targets = make(map[string]string)
			}
			targets[target] = native
		}
	}
	if targets == nil {
		return ctx
	}
	canonical, _ := core.GetCanonicalModel(ctx)
	canonical.Requested = requested
	canonical.Targets = targets
	return core.WithCanonicalModel(ctx, canonical)
}

func (a *Application) analyzeRequest(ctx context.Context, r *http.Request, pr *proxyRequest) {
	pr.requestLogger.Debug("Proxy handler called", "path", r.URL.Path, "method", r.Method)

	rl := a.Config.Server.RateLimits
	pr.clientIP = util.GetClientIP(r, rl.TrustProxyHeaders, rl.TrustedProxyCIDRsParsed)

	pathResolutionStart := time.Now()
	pr.targetPath = a.stripRoutePrefix(ctx, r.URL.Path)

	// inspector chain figures out which endpoints can handle this request (ollama vs openai)
	// and extracts model requirements. failures here are non-fatal - we'll spray and pray
	profile, err := a.inspectorChain.Inspect(ctx, r, pr.targetPath)
	if err != nil {
		pr.requestLogger.Warn("Request inspection failed, continuing with all endpoints", "error", err)
	}
	if profile != nil {
		profile.Client = domain.ClientFrom(ctx)
		profile.ViaOlla = domain.IsViaOlla(ctx)
		profile.NamedHosts = domain.NamedHosts(ctx)
		profile.InspectionMeta.Store(inspectionMetaNamingKey, a.naming(ctx))
	}
	pr.profile = profile

	if profile != nil && profile.ModelName != "" {
		pr.model = profile.ModelName
		pr.stats.Model = pr.model
	}

	pr.stats.PathResolutionMs = time.Since(pathResolutionStart).Milliseconds()
}

// markUpstreamServerError flags a request whose client got a 5xx, so translator stats
// count it as failed. The proxy engines relay a backend 5xx without returning an error,
// so nothing else sets hadError on that path; 4xx stays a success, matching the WARN
// rule on "Request completed".
func (pr *proxyRequest) markUpstreamServerError() {
	if pr.upstreamStatus >= http.StatusInternalServerError {
		pr.hadError = true
	}
}

// captureStickyOutcome copies the sticky session result and the client-supplied session id
// into pr so logRequestResult surfaces them. Every handler that logs a completed request
// must call this after endpoint selection; without it, provider routes silently drop the
// fields from their "Request completed" log line (#178, regression from #139).
// The outcome pointer is allocated in injectStickyKeyWithBody and filled by the balancer
// wrapper before Select() returns, so no lock is needed here.
func (pr *proxyRequest) captureStickyOutcome(ctx context.Context, r *http.Request) {
	if outcome, ok := constants.GetStickyOutcome(ctx); ok && outcome != nil {
		pr.stickyOutcome = outcome.Result
		pr.stickySource = outcome.Source
	}
	pr.sessionID = r.Header.Get(constants.HeaderXOllaSessionID)
}

// injectStickyKey computes the affinity key for this request and injects it into the context.
// It reads up to prefix_hash_bytes of the request body (for prefix hashing) then restores the
// body so downstream handlers see it intact. The StickyOutcome pointer lets the wrapper report
// its hit/miss/repin decision back to the handler without an extra context lookup.
func (a *Application) injectStickyKey(ctx context.Context, r *http.Request, modelName string) (context.Context, *http.Request, *balancer.StickyOutcome) {
	cfg := a.Config.Proxy.StickySessions

	if balancer.NeedsFullBody(r, cfg) {
		body := a.bufferBody(r)
		return a.injectStickyKeyWithBody(ctx, r, modelName, body)
	}

	// Read a small prefix of the body for prefix_hash; restore it afterwards.
	// We cap at cfg.PrefixHashBytes+1 to handle the case where the body is exactly
	// that length without allocating an oversized buffer.
	var bodySnap []byte
	limit := cfg.PrefixHashBytes
	if limit <= 0 {
		limit = 512
	}
	if buffered, ok := r.Body.(*core.BufferedBody); ok {
		// Wrapping it would hide the buffer from the retry handler, at the cost of a copy.
		if body, unread := buffered.Unread(); unread {
			return a.injectStickyKeyWithBody(ctx, r, modelName, body[:min(len(body), limit+1)])
		}
	}
	if r.Body != nil && r.ContentLength != 0 {
		snap, readErr := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
		// Restore any bytes already consumed, even on partial-read error, so the
		// downstream proxy always sees a complete body.
		if len(snap) > 0 {
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(snap), r.Body))
		}
		if readErr == nil {
			bodySnap = snap
		}
	}

	return a.injectStickyKeyWithBody(ctx, r, modelName, bodySnap)
}

// nestedTooDeeply leaves out encoded bodies, whose bytes may look like brackets by chance.
// Nothing here decodes them, and what looks into bodies has limits of its own.
func (a *Application) nestedTooDeeply(r *http.Request) bool {
	return util.BodyEncoding(r.Header) == "" && util.JSONTooDeep(a.bufferBody(r))
}

// admitDepth refuses a body that is nested too deeply to look through. It answers the
// request and returns false then.
func (a *Application) admitDepth(w http.ResponseWriter, r *http.Request, pr *proxyRequest) bool {
	if !a.nestedTooDeeply(r) {
		if body, ok := r.Body.(*core.BufferedBody); ok && pr.contentLength < 0 {
			pr.contentLength = int64(body.Len())
		}
		return true
	}
	a.logRequestRejected(pr, http.StatusBadRequest, util.ErrJSONTooDeep.Error())
	writeAPIError(w, pr.targetPath, http.StatusBadRequest, "", util.ErrJSONTooDeep.Error())
	return false
}

// bufferBody reads the whole body for the conversation source or the request's rank and
// restores it, or returns nil when the body cannot be used. The retry handler buffers every body
// anyway, so handing it this buffer keeps the memory cost the same. The size limit
// has already been applied to r.Body by the security middleware.
func (a *Application) bufferBody(r *http.Request) []byte {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return nil
	}
	if buffered, ok := r.Body.(*core.BufferedBody); ok {
		if body, unread := buffered.Unread(); unread {
			return body
		}
	}
	orig := r.Body
	body, err := io.ReadAll(orig)
	if err != nil {
		// Replay what arrived and then the same error, so the proxy path reports
		// it (e.g. 413) instead of forwarding a truncated body as if complete.
		r.Body = &failedBody{Reader: bytes.NewReader(body), Closer: orig, err: err}
		return nil
	}
	r.Body = core.NewBufferedBody(body, orig)
	return body
}

// failedBody yields the bytes read before a failure, then the failure itself.
type failedBody struct {
	*bytes.Reader
	io.Closer
	err error
}

func (b *failedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		return n, b.err
	}
	return n, err
}

// WriteTo hides bytes.Reader's own, which would let io.Copy finish without error.
func (b *failedBody) WriteTo(w io.Writer) (int64, error) {
	n, err := b.Reader.WriteTo(w)
	if err != nil {
		return n, err
	}
	return n, b.err
}

// injectStickyKeyWithBody is the core sticky key injection path when the body has
// already been buffered by the caller (e.g. the translation handler reads the full
// body to extract the model name before we reach this point). Passing the bytes in
// avoids a second read/restore cycle on the same reader.
func (a *Application) injectStickyKeyWithBody(ctx context.Context, r *http.Request, modelName string, body []byte) (context.Context, *http.Request, *balancer.StickyOutcome) {
	cfg := a.Config.Proxy.StickySessions
	if client := domain.ClientFrom(ctx); client != nil {
		// Pins are per client: two users must not share or steer each other's, whether by
		// sending the same text or the same session ID. A name cannot contain a space.
		modelName = client.Name + " " + modelName
	}
	outcome := &balancer.StickyOutcome{}
	ctx = constants.WithStickyAffinity(ctx, balancer.ComputeStickyAffinity(r, modelName, cfg, body))
	ctx = constants.WithStickyOutcome(ctx, outcome)
	r = r.WithContext(ctx)

	return ctx, r, outcome
}

// setStickyResponseHeadersFromRequest reads the StickyOutcome from the request context
// and writes the sticky session headers. Used by sub-handlers that have *http.Request
// but not the outcome pointer directly. Must be called before w.WriteHeader().
func (a *Application) setStickyResponseHeadersFromRequest(w http.ResponseWriter, r *http.Request) {
	outcome, _ := constants.GetStickyOutcome(r.Context())
	a.setStickyResponseHeaders(w, r, outcome)
}

// setStickyResponseHeaders writes sticky session outcome headers so clients can observe
// affinity routing decisions. When the client provided an explicit session ID header,
// we echo it back so stateless clients can track their own session.
func (a *Application) setStickyResponseHeaders(w http.ResponseWriter, r *http.Request, outcome *balancer.StickyOutcome) {
	if outcome == nil {
		return
	}
	if outcome.Result != "" {
		w.Header().Set(constants.HeaderXOllaStickySession, outcome.Result)
	}
	if outcome.Source != "" && outcome.Source != "none" {
		w.Header().Set(constants.HeaderXOllaStickyKeySource, outcome.Source)
	}
	if outcome.Source == "session_header" {
		if sid := r.Header.Get(constants.HeaderXOllaSessionID); sid != "" {
			w.Header().Set(constants.HeaderXOllaSessionID, sid)
		}
	}
}

func (a *Application) getCompatibleEndpoints(ctx context.Context, pr *proxyRequest) ([]*domain.Endpoint, error) {
	return a.acceptingEndpoints(ctx, pr, func(ctx context.Context) ([]*domain.Endpoint, error) {
		return a.selectCompatibleEndpoints(ctx, pr)
	})
}

// firstLookWait is how long a request waits for a host that may have its model and has not been
// asked yet, since Olla has just started or the host is new. Most are asked within a moment, and
// a client that gives up at the first error is then served all the same.
const firstLookWait = 5 * time.Second

// acceptingEndpoints is acceptingNow, and while that finds none and may yet, it waits for a while.
func (a *Application) acceptingEndpoints(ctx context.Context, pr *proxyRequest, choose func(context.Context) ([]*domain.Endpoint, error)) ([]*domain.Endpoint, error) {
	held := a.holdBody(pr)
	defer held.release()
	a.awaitChatLists(ctx, held)
	for deadline := time.Now().Add(firstLookWait); ; {
		// Before the choice, or one that is asked in between would be missed.
		pending := a.firstLooksPending(ctx)
		endpoints, err := a.acceptingNow(ctx, pr, choose)
		if err == nil && pr.oldLists {
			if held.mayWait() && a.awaitLists(ctx, deadline) {
				continue
			}
			// Meanwhile another host may have turned out to have the model.
			endpoints, err = a.acceptingNow(ctx, pr, choose)
			if err == nil && pr.oldLists {
				endpoints = pr.withoutAwaited(endpoints)
			}
			return endpoints, err
		}
		if err != nil || len(endpoints) > 0 || pending == 0 || pr.pausedWhy != newHostError {
			return endpoints, err
		}
		for a.firstLooksPending(ctx) >= pending && a.mayStillTurnUp(ctx, pr) {
			if ctx.Err() != nil || time.Now().After(deadline) || !held.mayWait() {
				return endpoints, err
			}
			time.Sleep(firstLookPoll)
		}
		pr.paused, pr.pausedWhy, pr.profile.RoutingDecision = false, "", nil
	}
}

// maxHeldBodies is how many bytes of requests may wait for hosts to be asked, before they have a
// place in the queue that counts them. Long conversations are around a megabyte, so this is enough
// for dozens of them, and little next to what the requests take once they are on their way.
const maxHeldBodies = 64 << 20

// heldBody is the part of that which one request takes while it waits.
type heldBody struct {
	all   *atomic.Int64
	size  int64
	holds bool
}

func (a *Application) holdBody(pr *proxyRequest) *heldBody {
	size := pr.contentLength
	if size < 0 {
		size = maxHeldBodies // nobody knows, so it counts as a long one
	}
	return &heldBody{all: &a.heldBodies, size: size}
}

// mayWait takes the part. Without it the request goes on as if the wait were over. One that is
// alone may wait whatever its size.
func (h *heldBody) mayWait() bool {
	if h.holds {
		return true
	}
	if all := h.all.Add(h.size); all > maxHeldBodies && all > h.size {
		h.all.Add(-h.size)
		return false
	}
	h.holds = true
	return true
}

func (h *heldBody) release() {
	if h.holds {
		h.all.Add(-h.size)
	}
}

// awaitLists waits until one of the hosts that the client may use has said which models it has
// now, and reports whether it has. Any of them may have got the model since the last run.
func (a *Application) awaitLists(ctx context.Context, deadline time.Time) bool {
	awaited := func() (n int) {
		if a.repository == nil {
			return 0
		}
		endpoints, err := a.repository.GetAll(ctx)
		if err != nil {
			return 0
		}
		for _, endpoint := range usableEndpoints(ctx, endpoints) {
			said := endpoint.Availability
			if (said.ListAwaited() || said.FirstLookPending()) && (endpoint.LastChecked.IsZero() || endpoint.Status.IsRoutable()) {
				n++
			}
		}
		return n
	}
	before := awaited()
	for now := before; now > 0 && now == before; now = awaited() {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
		time.Sleep(firstLookPoll)
	}
	return before > 0
}

// chatListWait is how long a conversation from before a restart waits for the hosts to say which
// of them has it. A healthy host has said so within a moment, and to read a long conversation
// again on another one takes longer than this.
const chatListWait = 3 * time.Second

// awaitChatLists waits while a host that has just been found, or is being looked for, may be the
// one that keeps the request's conversation. New conversations wait for nothing, and no host is
// waited for twice.
func (a *Application) awaitChatLists(ctx context.Context, held *heldBody) {
	if a.seeksChatFn == nil || a.repository == nil {
		return
	}
	for deadline := time.Now().Add(chatListWait); time.Now().Before(deadline) && ctx.Err() == nil; time.Sleep(firstLookPoll) {
		all, err := a.repository.GetAll(ctx)
		if err != nil || !slices.ContainsFunc(all, func(e *domain.Endpoint) bool { return e.Availability.ChatsAwaited() }) {
			return // this is so for all but the first moments, so nothing else is looked at
		}
		all = usableEndpoints(ctx, all)
		awaited := slices.ContainsFunc(all, func(e *domain.Endpoint) bool {
			return e.Availability.ChatsAwaited() && (e.LastChecked.IsZero() || e.Status.IsRoutable()) && len(e.Availability.Holds()) == 0
		})
		if !awaited || !a.seeksChatFn(ctx, all) || !held.mayWait() {
			return
		}
	}
}

// firstLookPoll is between two looks whether a new host has been asked.
const firstLookPoll = 25 * time.Millisecond

// firstLooksPending is how many hosts that the client may use have not been asked yet.
func (a *Application) firstLooksPending(ctx context.Context) (pending int) {
	if a.repository == nil {
		return 0
	}
	endpoints, err := a.repository.GetAll(a.present(ctx))
	if err != nil {
		return 0
	}
	for _, endpoint := range endpoints {
		if endpoint.Availability.FirstLookPending() {
			pending++
		}
	}
	return pending
}

// acceptingNow returns what choose finds, less the endpoints that would have to load
// the model first and must not. If that leaves none, it notes whether the reason is a pause,
// so that the client is told to come back rather than that there is no such model.
func (a *Application) acceptingNow(ctx context.Context, pr *proxyRequest, choose func(context.Context) ([]*domain.Endpoint, error)) ([]*domain.Endpoint, error) {
	pr.oldLists = false
	choose = a.withNeededContext(ctx, pr, choose)
	if floor := qualityFloorOf(pr.profile); floor != nil && floor.rule != nil && !floor.named && a.pinnedModelFn != nil {
		floor.kept = a.pinnedModelFn(ctx)
	}
	if endpoints := a.endpointsToWaitFor(ctx, pr, choose); len(endpoints) > 0 {
		return endpoints, nil
	}
	endpoints, err := choose(ctx)
	if err != nil {
		return nil, err
	}
	endpoints = a.preferNewLists(pr, domain.AcceptingRequests(endpoints, pr.wantedModels))
	if len(endpoints) == 0 && a.mayTurnUp(ctx, pr) {
		pr.askAgain()
		return nil, nil
	}
	if len(endpoints) > 0 || !a.anyRestricted(ctx) {
		return endpoints, nil
	}

	var decision *domain.ModelRoutingDecision
	if pr.profile != nil {
		decision = pr.profile.RoutingDecision
	}
	others, err := choose(domain.WithPausedEndpoints(ctx))
	if err != nil || len(others) == 0 {
		if pr.profile != nil {
			pr.profile.RoutingDecision = decision
		}
		return nil, nil
	}
	pr.paused = true
	if pr.profile != nil {
		pr.profile.RoutingDecision = ports.NewRoutingDecision("availability", ports.RoutingActionRejected, "paused")
	}
	return nil, nil
}

// preferNewLists leaves out the endpoints of which it is only known from before the start that
// they have the model, if others surely have it.
func (a *Application) preferNewLists(pr *proxyRequest, endpoints []*domain.Endpoint) []*domain.Endpoint {
	if pr.model == "" || pr.profile == nil {
		return endpoints
	}
	sure := slices.DeleteFunc(slices.Clone(endpoints), (*domain.Endpoint).MayLackModels)
	if len(sure) == 0 {
		pr.oldLists = len(endpoints) > 0
		return endpoints
	}
	return sure
}

// withoutAwaited leaves out the endpoints that are still to say which models they have now: one
// may answer that it has no such model, and a client gives up then. If nothing is left, the client
// is told to come back. One that was asked and did not say may be used, as it would otherwise stay
// out of use for as long as its list fails.
func (pr *proxyRequest) withoutAwaited(endpoints []*domain.Endpoint) []*domain.Endpoint {
	endpoints = slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool { return e.Availability.ListAwaited() })
	if len(endpoints) == 0 {
		pr.askAgain()
	}
	return endpoints
}

// askAgain makes the answer one that asks the client to come back.
func (pr *proxyRequest) askAgain() {
	pr.paused, pr.pausedWhy = true, newHostError
	pr.profile.RoutingDecision = ports.NewRoutingDecision("availability", ports.RoutingActionRejected, "new host")
}

// mayTurnUp reports whether the model that nothing here has may be on a host that is new, or that
// this Olla does not know yet because it has just started. A request that came in before the host counts
// too, since the client will ask again.
func (a *Application) mayTurnUp(ctx context.Context, pr *proxyRequest) bool {
	if pr.profile == nil || a.repository == nil {
		return false
	}
	pr.hostsOff = false
	if decision := pr.profile.RoutingDecision; decision != nil && decision.StatusCode != http.StatusNotFound {
		if pr.hostsOff = strings.HasPrefix(decision.Reason, constants.RoutingReasonModelUnavailable); !pr.hostsOff {
			return false
		}
	}
	return a.mayStillTurnUp(ctx, pr)
}

// mayStillTurnUp is the part of mayTurnUp that changes while a request waits. If the model is
// known to be on a host, a wait is only worth it until that one has been checked.
func (a *Application) mayStillTurnUp(ctx context.Context, pr *proxyRequest) bool {
	endpoints, err := a.repository.GetAll(a.present(ctx))
	if err != nil {
		return false
	}
	models := append(slices.Clone(a.modelsFor(ctx, pr.model)), pr.model)
	return slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool {
		if pr.hostsOff && (!e.Availability.FirstLookPending() || !e.LastChecked.IsZero() && e.Status != domain.StatusHealthy) {
			return false
		}
		return e.Availability.MayStillHave(models, pr.stats.StartTime)
	})
}

// anyRestricted reports whether an endpoint is out of use for a reason other than health.
func (a *Application) anyRestricted(ctx context.Context) bool {
	endpoints, err := a.discoveryService.GetHealthyEndpoints(domain.WithPausedEndpoints(ctx))
	return err == nil && slices.ContainsFunc(usableEndpoints(ctx, endpoints), func(e *domain.Endpoint) bool {
		return e.Availability.OnlyWhenLoaded() || e.Availability.Paused() != ""
	})
}

// modelChoice returns the choice of models that the routing has left, or nil if it is settled.
func (pr *proxyRequest) modelChoice() *domain.ModelChoice {
	if pr.profile == nil {
		return nil
	}
	raw, _ := pr.profile.InspectionMeta.Load(constants.InspectionMetaModelChoiceKey)
	choice, _ := raw.(*domain.ModelChoice)
	return choice
}

// wantedModels lists what this request may ask endpoint for.
func (pr *proxyRequest) wantedModels(endpoint *domain.Endpoint) []string {
	if choice := pr.modelChoice(); choice != nil {
		return choice.Candidates(endpoint.URLString)
	}
	return []string{pr.model}
}

func (a *Application) selectCompatibleEndpoints(ctx context.Context, pr *proxyRequest) ([]*domain.Endpoint, error) {
	endpoints, err := a.discoveryService.GetHealthyEndpoints(ctx)
	if err != nil {
		pr.requestLogger.Error("Failed to get healthy endpoints", "error", err)
		return nil, fmt.Errorf("no healthy endpoints available: %w", err)
	}
	endpoints = usableEndpoints(ctx, endpoints)

	compatibleEndpoints := a.filterEndpointsByProfile(endpoints, pr.profile, pr.requestLogger)

	// Again: a routing strategy may refresh discovery and return endpoints of its own.
	return usableEndpoints(ctx, compatibleEndpoints), nil
}

func (a *Application) executeProxyRequest(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoints []*domain.Endpoint, pr *proxyRequest) error {
	ctx, r = a.prepareProxyContext(ctx, r, pr)

	return a.proxyService.ProxyRequestToEndpoints(ctx, w, r, endpoints, pr.stats, pr.requestLogger)
}

func (a *Application) logRequestStart(pr *proxyRequest, endpointCount int) {
	// Log essential operational info at INFO level
	logFields := []any{
		"client_ip", pr.clientIP,
		"method", pr.method,
		"path", pr.path,
		"compatible_endpoints", endpointCount,
	}

	// Add user agent if present
	if pr.userAgent != "" {
		logFields = append(logFields, "user_agent", pr.userAgent)
	}

	// Add model if identified
	if pr.model != "" {
		logFields = append(logFields, "model", pr.model)
	}

	// Add content length if it's a POST/PUT with body
	if pr.contentLength > 0 {
		logFields = append(logFields, "content_length", pr.contentLength)
	}

	logFields = appendClientField(logFields, pr)

	// translator_mode is only set on translation handler requests
	if pr.translatorMode != "" {
		logFields = append(logFields, "translator_mode", string(pr.translatorMode))
	}

	// A request with no routable endpoint is about to be logged by logRequestRejected, which
	// carries the same identifying fields and is sampled. Writing Info here as well would
	// leave an unthrottled line per request for a client repeating an unknown model.
	if endpointCount == 0 {
		pr.requestLogger.Debug("Request received", logFields...)
	} else {
		pr.requestLogger.Info("Request received", logFields...)
	}

	// Log additional details at DEBUG level
	debugFields := []any{
		"target_path", pr.targetPath,
		"path_resolution_ms", pr.stats.PathResolutionMs,
		"query", pr.query,
		"content_type", pr.contentType,
	}

	pr.requestLogger.Debug("Request details", debugFields...)
}

// logRequestRejected records a request that never reached the proxy engine because
// endpoint selection produced no routable target. Kept distinct from logRequestResult's
// "completed"/"failed" outcomes so a fail-fast rejection (e.g. strict model_not_found)
// is surfaced as a rejection rather than a successful completion (#191).
func (a *Application) logRequestRejected(pr *proxyRequest, status int, reason string) {
	if !a.rejectLog.allowRequest(pr.clientIP, status) {
		return
	}
	duration := time.Since(pr.stats.StartTime)

	logFields := []any{
		"client_ip", pr.clientIP,
		"path", pr.path,
		"status", status,
		"reason", reason,
		"duration_ms", duration.Milliseconds(),
	}

	if pr.model != "" {
		logFields = append(logFields, "model", pr.model)
	}
	logFields = appendRankFields(logFields, pr)
	logFields = appendClientField(logFields, pr)

	// routing fields explain why nothing was routable (strategy/action/reason)
	if rd := pr.stats.RoutingDecision; rd != nil {
		if rd.Strategy != "" {
			logFields = append(logFields, "routing_strategy", rd.Strategy)
		}
		if rd.Action != "" {
			logFields = append(logFields, "routing_action", rd.Action)
		}
		if rd.Reason != "" {
			logFields = append(logFields, "routing_reason", rd.Reason)
		}
	}

	pr.requestLogger.Warn("Request rejected", logFields...)
}

var errStreamAborted = errors.New("response aborted after bytes were sent to the client")

func (a *Application) logRequestResult(pr *proxyRequest, err error) {
	pr.refusal = refusalCode(err)
	// A chunked body over the size cap fails mid-read and is answered 413 by handleProxyError.
	// It is a client rejection, so it takes the sampled path rather than an ERROR per request.
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		a.logRequestRejected(pr, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	// Load, not a failure, and it comes in bursts, so it takes the sampled path too.
	if refused, ok := errors.AsType[*domain.AdmissionError](err); ok {
		a.logRequestRejected(pr, refused.Status, refused.Error())
		return
	}

	// A translator panic after the first byte is recovered and the handler returns nil, so
	// the caller sees no error; abortStream is the signal that the client got a truncated
	// response. Without this it would be logged as a clean completion at INFO.
	if err == nil && pr.abortStream {
		err = errStreamAborted
	}

	duration := time.Since(pr.stats.StartTime)

	if err != nil {
		logFields := a.buildLogFields(pr, duration)
		// What the client actually got, so a truncated 200 reads differently from a 502.
		if pr.upstreamStatus > 0 {
			logFields = append(logFields, "http_status", pr.upstreamStatus)
		}
		if pr.clientGone || errors.Is(err, context.Canceled) {
			// Not an operator-actionable failure; keep it findable at debug.
			pr.requestLogger.Debug("Request cancelled by client", append([]any{"error", err}, logFields...)...)
			return
		}
		pr.requestLogger.Error("Request failed", append([]any{"error", err}, logFields...)...)
		return
	}

	a.logRequestCompleted(pr, duration)
}

// logRequestCompleted logs a finished request: essential fields at INFO (WARN for a backend
// 5xx), full metrics at DEBUG.
func (a *Application) logRequestCompleted(pr *proxyRequest, duration time.Duration) {
	// Log essential completion info at INFO level
	infoFields := []any{
		"endpoint", pr.stats.EndpointName,
		"duration_ms", duration.Milliseconds(),
		"status", "completed",
	}

	if pr.upstreamStatus > 0 {
		infoFields = append(infoFields, "http_status", pr.upstreamStatus)
	}

	if pr.model != "" {
		infoFields = append(infoFields, "model", pr.model)
	}

	if pr.stats.TotalBytes > 0 {
		infoFields = append(infoFields, "total_bytes", pr.stats.TotalBytes)
	}

	// translator_mode is only set on translation handler requests
	if pr.translatorMode != "" {
		infoFields = append(infoFields, "translator_mode", string(pr.translatorMode))
	}

	infoFields = appendProviderMetricFields(infoFields, pr.stats.ProviderMetrics)

	// routing fields at INFO so operators can see the strategy without enabling DEBUG
	if rd := pr.stats.RoutingDecision; rd != nil {
		if rd.Strategy != "" {
			infoFields = append(infoFields, "routing_strategy", rd.Strategy)
		}
		if rd.Action != "" {
			infoFields = append(infoFields, "routing_action", rd.Action)
		}
		if rd.Reason != "" {
			infoFields = append(infoFields, "routing_reason", rd.Reason)
		}
	}

	// "disabled" carries no signal; omit it to avoid noise in deployments without sticky sessions
	if pr.stickyOutcome != "" && pr.stickyOutcome != "disabled" {
		infoFields = append(infoFields, "sticky_outcome", pr.stickyOutcome)
	}

	infoFields = appendRankFields(infoFields, pr)
	infoFields = appendClientField(infoFields, pr)
	infoFields = appendQueueField(infoFields, pr)

	// the client-supplied session id, logged alongside the outcome so affinity
	// routing can be traced without enabling DEBUG
	if pr.sessionID != "" {
		infoFields = append(infoFields, "session_id", pr.sessionID)
	}

	// FallbackReasonNone is the empty string (passthrough succeeded); omit it
	// because it would appear on the majority of requests and adds no signal
	if pr.translatorFallbackReason != "" {
		infoFields = append(infoFields, "fallback_reason", pr.translatorFallbackReason)
	}

	// A backend 5xx is a backend fault the operator should see when filtering on WARN.
	// It is per request by design: unlike Olla's own rejections (sampled by
	// logRequestRejected) this is the only record of what the backend said. Backend 4xx
	// is the caller's problem and stays at Info.
	if pr.upstreamStatus >= http.StatusInternalServerError {
		pr.requestLogger.Warn("Request completed", infoFields...)
	} else {
		pr.requestLogger.Info("Request completed", infoFields...)
	}

	// Log detailed metrics at DEBUG level
	debugFields := a.buildLogFields(pr, duration)
	pr.requestLogger.Debug("Request metrics", debugFields...)
}

// appendProviderMetricFields adds the backend-reported usage fields that are worth an INFO line.
func appendProviderMetricFields(fields []any, pm *domain.ProviderMetrics) []any {
	if pm == nil {
		return fields
	}
	if pm.InputTokens > 0 {
		fields = append(fields, "input_tokens", pm.InputTokens)
	}
	if pm.OutputTokens > 0 {
		fields = append(fields, "output_tokens", pm.OutputTokens)
	}
	if pm.TotalTokens > 0 {
		fields = append(fields, "total_tokens", pm.TotalTokens)
	}
	if pm.TokensPerSecond > 0 {
		fields = append(fields, "tokens_per_sec", fmt.Sprintf("%.1f", pm.TokensPerSecond))
	}
	if pm.TTFTMs > 0 {
		fields = append(fields, "ttft_ms", pm.TTFTMs)
	}
	// the model the backend actually ran, which can differ from the requested alias
	if pm.Model != "" {
		fields = append(fields, "provider_model", pm.Model)
	}
	return fields
}

func (a *Application) buildLogFields(pr *proxyRequest, duration time.Duration) []any {
	fields := []any{
		"endpoint", pr.stats.EndpointName,
		"model", pr.model,
		"client_ip", pr.clientIP,
		"total_bytes", pr.stats.TotalBytes,
		"duration_ms", duration.Milliseconds(),
		"latency_ms", pr.stats.Latency,
		"request_processing_ms", pr.stats.RequestProcessingMs,
		"backend_response_ms", pr.stats.BackendResponseMs,
		"first_data_ms", pr.stats.FirstDataMs,
		"streaming_ms", pr.stats.StreamingMs,
		"header_processing_ms", pr.stats.HeaderProcessingMs,
		"path_resolution_ms", pr.stats.PathResolutionMs,
		"selection_ms", pr.stats.SelectionMs,
	}

	if pr.stats.EndpointName == "" {
		fields = append(fields, "target_path", pr.targetPath)
	}

	// "none" means no sticky session is active, which adds no useful signal at DEBUG
	if pr.stickySource != "" && pr.stickySource != "none" {
		fields = append(fields, "sticky_source", pr.stickySource)
	}
	fields = appendRankFields(fields, pr)
	fields = appendClientField(fields, pr)
	fields = appendQueueField(fields, pr)
	// also carried here so failed requests and the detailed metrics line keep
	// the session id (the success path logs it at INFO)
	if pr.sessionID != "" {
		fields = append(fields, "session_id", pr.sessionID)
	}

	// Add provider metrics if available (detailed view)
	if pr.stats.ProviderMetrics != nil {
		pm := pr.stats.ProviderMetrics
		if pm.InputTokens > 0 {
			fields = append(fields, "input_tokens", pm.InputTokens)
		}
		if pm.OutputTokens > 0 {
			fields = append(fields, "output_tokens", pm.OutputTokens)
		}
		if pm.TotalTokens > 0 {
			fields = append(fields, "total_tokens", pm.TotalTokens)
		}
		if pm.TokensPerSecond > 0 {
			fields = append(fields, "tokens_per_sec", pm.TokensPerSecond)
		}
		if pm.TTFTMs > 0 {
			fields = append(fields, "ttft_ms", pm.TTFTMs)
		}
		if pm.PromptMs > 0 {
			fields = append(fields, "prompt_ms", pm.PromptMs)
		}
		if pm.GenerationMs > 0 {
			fields = append(fields, "generation_ms", pm.GenerationMs)
		}
		if pm.Model != "" {
			fields = append(fields, "provider_model", pm.Model)
		}
		if pm.FinishReason != "" {
			fields = append(fields, "finish_reason", pm.FinishReason)
		}
	}

	return fields
}

func (a *Application) handleEndpointError(w http.ResponseWriter, pr *proxyRequest, err error) {
	pr.requestLogger.Error("Failed to get endpoints", "error", err)
	a.writeProxyFailure(w, pr, http.StatusBadGateway, fmt.Errorf("service unavailable: %w", err))
}

// answerProxyError answers a request that the engine could not serve, unless the answer has
// begun already: what was sent cannot be taken back, and an error after it would be taken for a
// part of it. Only w.Started() tells, since headers may be set long before they are sent.
//
// What went wrong inside stays in the log. A 4xx is about the request, so the client is told, and
// a peer marks its own as its own.
func (a *Application) answerProxyError(w *core.ResponseStartedWriter, pr *proxyRequest, err error) {
	if w.Started() {
		return
	}
	if refused, ok := errors.AsType[*domain.AdmissionError](err); ok {
		setQueueHeaders(w, refused)
		w.Header().Set(constants.HeaderXOllaRequestID, pr.stats.RequestID)
		writeAPIError(w, pr.targetPath, refused.Status, "", refused.Error())
		return
	}
	// The limit for bodies without a Content-Length is only met while reading. It gets the
	// answer that the check beforehand gives to the others.
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeAPIError(w, pr.targetPath, http.StatusRequestEntityTooLarge, "", "Request body too large")
		return
	}
	if errors.Is(err, core.ErrEndpointsPaused) {
		setPausedRetryAfter(w)
		writeAPIError(w, pr.targetPath, http.StatusServiceUnavailable, "", pausedError)
		return
	}
	status := http.StatusBadGateway
	if refusal, ok := errors.AsType[*core.RefusalError](err); ok {
		// A 5xx of one of Olla's own hosts is relayed as ever; a peer's may name its hosts.
		if refusal.Status < http.StatusInternalServerError || refusal.FromHost() {
			writeRefusal(w, refusal)
			return
		}
		copyRetryAfter(w, refusal)
		status = refusal.Status
	} else if errors.Is(err, core.ErrPeerUnserved) {
		status = http.StatusServiceUnavailable // nobody has begun with it
	}
	a.writeProxyFailure(w, pr, status, err)
}

// logNoCompatibleFallback records the widen-to-all fallback; translator routes expect it for a
// chat-less fleet and log it at Debug (see RequestProfile.QuietNoMatchFallback).
func logNoCompatibleFallback(log logger.StyledLogger, profile *domain.RequestProfile, total int) {
	logFn := log.Warn
	if profile.QuietNoMatchFallback {
		logFn = log.Debug
	}
	logFn("No compatible endpoints found for path, falling back to all endpoints",
		"path", profile.Path,
		"supported_by", profile.SupportedBy,
		"total_endpoints", total)
}

func (a *Application) stripRoutePrefix(ctx context.Context, path string) string {
	return util.StripRoutePrefix(ctx, path)
}

// filterEndpointsByPlatform is stage 1 of filterEndpointsByProfile: platform
// compatibility (ollama can't handle openai requests etc). failedClosed reports
// a provider-scoped request with no endpoint of that type, where the caller must
// return the empty set rather than fall back to another provider.
func filterEndpointsByPlatform(endpoints []*domain.Endpoint, profile *domain.RequestProfile, logger logger.StyledLogger) (filtered []*domain.Endpoint, failedClosed bool) {
	if profile == nil || len(profile.SupportedBy) == 0 {
		logger.Debug("No profile filtering applied", "total_endpoints", len(endpoints))
		return endpoints, false
	}

	compatible := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		// Normalise endpoint type to handle variations (e.g., lmstudio -> lm-studio)
		normalizedType := NormaliseProviderType(endpoint.Type)
		if profile.IsCompatibleWith(normalizedType) {
			compatible = append(compatible, endpoint)
		}
	}

	if len(compatible) > 0 {
		logger.Debug("Filtered endpoints by profile compatibility",
			"path", profile.Path,
			"compatible_count", len(compatible),
			"total_count", len(endpoints),
			"supported_by", profile.SupportedBy)
		return compatible, false
	}

	if profile.FailClosedOnNoMatch {
		// Provider-scoped request (e.g. /olla/vllm/) with zero healthy
		// endpoints of that type: return the empty set so the caller's
		// existing no-routable-endpoints path produces a proper 404/503,
		// instead of silently crossing into another provider type.
		// Debug, not Warn: a client can repeat this at wire speed. The sampled
		// "Request rejected" line carries the cause ("No <type> endpoints available").
		logger.Debug("No compatible endpoints found for provider-scoped path, failing closed",
			"path", profile.Path,
			"supported_by", profile.SupportedBy,
			"total_endpoints", len(endpoints))
		return nil, true
	}
	logNoCompatibleFallback(logger, profile, len(endpoints))
	return endpoints, false
}

// three-stage filtering pipeline that progressively narrows down endpoints.
// starts broad (platform compatibility), then capabilities (vision, embeddings),
// finally specific model availability. each stage falls back gracefully.
func (a *Application) filterEndpointsByProfile(endpoints []*domain.Endpoint, profile *domain.RequestProfile, logger logger.StyledLogger) []*domain.Endpoint {
	profileFiltered, failedClosed := filterEndpointsByPlatform(endpoints, profile, logger)
	if failedClosed {
		return nil
	}

	// stage 2: capability filtering (vision requests need vision models).
	// only for model-less requests: capability tags are heuristic, so when the
	// caller names a model, stage 3 alone decides which endpoints host it. a
	// tag on some other model must never evict the hosts of the requested one.
	if profile != nil && profile.ModelName == "" && profile.ModelCapabilities != nil && a.modelRegistry != nil {
		capabilityFiltered, refusal := a.filterEndpointsByCapabilities(profileFiltered, profile, logger)
		if refusal != nil {
			// empty result makes dispatchToEndpoints answer with the decision's 503
			profile.RoutingDecision = refusal
			return []*domain.Endpoint{}
		}
		if len(capabilityFiltered) > 0 {
			profileFiltered = capabilityFiltered
		}
	}

	// stage 3: specific model filtering using routing strategy
	if profile != nil && profile.ModelName != "" && a.modelRegistry != nil {
		ctx := profileContext(profile)

		// a minimum quality widens or replaces the named model, alias or not
		if floor := qualityFloorOf(profile); floor != nil && floor.named {
			return a.resolveNamed(ctx, profile, floor, profileFiltered, func() []*domain.Endpoint {
				return a.routeExactly(ctx, profile, profileFiltered, logger)
			})
		} else if floor != nil {
			return a.resolveQualityEndpoints(ctx, profile, floor, profileFiltered, logger)
		}

		// aliases map one name to multiple backend-specific models, so they
		// need dedicated resolution rather than the standard single-model path
		if resolver := a.naming(ctx).resolver; resolver != nil && resolver.IsAlias(profile.ModelName) {
			return a.resolveAliasEndpoints(ctx, profile, profileFiltered, logger)
		}

		return a.routeExactly(ctx, profile, profileFiltered, logger)
	}

	return profileFiltered
}

// routeExactly returns the endpoints for the model that the request names.
func (a *Application) routeExactly(ctx context.Context, profile *domain.RequestProfile, profileFiltered []*domain.Endpoint, logger logger.StyledLogger) []*domain.Endpoint {
	// use new routing strategy method
	routableEndpoints, decision, err := a.routeModel(ctx, profile.ModelName, profileFiltered)

	// store routing decision for headers and metrics
	if decision != nil {
		profile.RoutingDecision = decision
	}

	if err != nil {
		// handle routing errors based on decision
		if decision != nil && decision.StatusCode > 0 {
			// no per-request WARN here: the final "Request rejected" line carries the
			// decision (routing_* fields) and is sampled per client
			// return empty to trigger appropriate error response
			return []*domain.Endpoint{}
		}

		logger.Warn("Model routing failed, using all compatible endpoints",
			"model", profile.ModelName,
			"error", err)
		return profileFiltered
	}

	logger.Debug("Model routing decision",
		"model", profile.ModelName,
		"strategy", decision.Strategy,
		"action", decision.Action,
		"routable", len(routableEndpoints),
		"compatible", len(profileFiltered))

	return routableEndpoints
}

// resolveAliasEndpoints handles model alias resolution. When a request uses an alias
// model name, this finds all endpoints that serve any of the aliased actual model names
// and stores a rewrite map in the profile so the proxy can replace the model name in
// the request body with the one the selected backend recognises.
func (a *Application) resolveAliasEndpoints(ctx context.Context, profile *domain.RequestProfile, candidates []*domain.Endpoint, logger logger.StyledLogger) []*domain.Endpoint {
	aliasName := profile.ModelName

	// resolve the alias to find the actual models each endpoint has
	var endpointModels map[string][]string
	if resolver := a.naming(ctx).resolver; resolver != nil {
		endpointModels = resolver.ResolveCandidates(ctx, aliasName, a.modelRegistry)
	}
	if len(endpointModels) == 0 {
		// Debug: a strict-routing miss is rejected right after this, and the sampled
		// "Request rejected" line reports it. Warning here would write one line per request.
		logger.Debug("Model alias resolved to no endpoints, falling back to standard routing",
			"alias", aliasName)

		// fall through to standard routing in case the alias name itself is a known model
		return a.routeByAliasName(ctx, aliasName, profile, candidates)
	}

	// filter candidates to only those that have one of the aliased models
	aliasEndpoints := endpointsWithModels(candidates, endpointModels)
	if len(aliasEndpoints) == 0 {
		logger.Debug("No healthy endpoints found for model alias",
			"alias", aliasName,
			"resolved_endpoints", len(endpointModels))

		// The alias resolved to real target models, but none of them are on a healthy/
		// compatible candidate. Rather than synthesising a rejection here, consult the
		// routing strategy for the alias name itself, exactly like the "resolved to no
		// endpoints at all" branch above - this is what lets optimistic routing with
		// fallback_behavior: all substitute a different endpoint instead of the request
		// being unconditionally rejected (#191 follow-up). Trade-off accepted: the
		// resulting rejection reason/status is whatever the registry reports for an
		// unknown model (typically model_not_found/404) rather than the alias-specific
		// model_unavailable/503 this branch used to synthesise; consistency with the
		// policy engine wins over status-code precision.
		return a.routeByAliasName(ctx, aliasName, profile, candidates)
	}

	// store the rewrite targets in the profile for use during request proxying
	choice := domain.NewModelChoice(endpointModels, nil)
	storeModelChoice(profile, choice)

	// set routing decision so downstream headers/metrics stay consistent
	profile.RoutingDecision = ports.NewRoutingDecision("alias", ports.RoutingActionRouted,
		fmt.Sprintf("alias %q resolved to %d endpoint(s)", aliasName, len(aliasEndpoints)))

	logger.Info("Model alias resolved",
		"alias", aliasName,
		"matched_endpoints", len(aliasEndpoints),
		"actual_models", choice.Models(),
		"total_candidates", len(candidates))

	return aliasEndpoints
}

// storeModelChoice leaves the models each endpoint may answer with in the profile, for
// prepareProxyContext to hand to the balancer and the proxy.
func storeModelChoice(profile *domain.RequestProfile, choice *domain.ModelChoice) {
	profile.SetInspectionMeta(constants.InspectionMetaModelChoiceKey, choice)
	profile.SetInspectionMeta(constants.InspectionMetaModelAliasMapKey, choice.Primaries())
}

// dropModelChoice takes back storeModelChoice.
func dropModelChoice(profile *domain.RequestProfile) {
	profile.InspectionMeta.Delete(constants.InspectionMetaModelChoiceKey)
	profile.InspectionMeta.Delete(constants.InspectionMetaModelAliasMapKey)
}

// endpointsWithModels keeps the endpoints that have an entry in models, by URL.
func endpointsWithModels(endpoints []*domain.Endpoint, models map[string][]string) []*domain.Endpoint {
	var kept []*domain.Endpoint
	for _, endpoint := range endpoints {
		if _, ok := models[endpoint.GetURLString()]; ok {
			kept = append(kept, endpoint)
		}
	}
	return kept
}

// routeByAliasName is the shared tail for both resolveAliasEndpoints fallback paths:
// alias resolution producing no endpoints at all, and alias resolution producing
// endpoints that don't intersect the healthy/compatible candidate set. Both cases treat
// the alias name as if it were a plain model name and hand the decision to the configured
// routing strategy, rather than the handler synthesising its own rejection - this is what
// lets fallback_behavior: all under optimistic routing substitute a different endpoint
// instead of always rejecting (#191 follow-up). It does NOT set the alias rewrite map:
// any endpoints returned here were not confirmed to serve one of the alias's actual
// target models, so the proxy must forward the original request body unchanged.
func (a *Application) routeByAliasName(ctx context.Context, aliasName string, profile *domain.RequestProfile, candidates []*domain.Endpoint) []*domain.Endpoint {
	routableEndpoints, decision, routeErr := a.routeModel(ctx, aliasName, candidates)
	if decision != nil {
		profile.RoutingDecision = decision
	}

	// A rejection must fail fast exactly like the non-alias path in filterEndpointsByProfile.
	// Returning candidates here would silently proxy to a compatible-but-wrong backend and
	// ignore the routing verdict (#191). Keyed on status code rather than the "rejected"
	// action string because writeNoRoutableEndpoints uses the same status-code contract,
	// and not every registry implementation reports rejections as "rejected" -
	// MemoryModelRegistry's base GetRoutableEndpointsForModel uses "no_model"/"no_healthy"
	// with 404/503. Keying on the action string would silently miss those and reintroduce
	// the bug this fix closes.
	if decision != nil && decision.StatusCode >= http.StatusBadRequest {
		return []*domain.Endpoint{}
	}

	if routeErr != nil || len(routableEndpoints) == 0 {
		return candidates
	}
	return routableEndpoints
}

// filterEndpointsByCapabilities narrows endpoints to hosts of a model with the capabilities a
// model-less request needs. It returns a rejection decision, and no endpoints, only when models
// with the capability exist and every host serving one is unhealthy: the request would otherwise
// fall back to hosts of a different kind. Capability tags are heuristic, so every other "nothing
// matched" case, including a capable host that is healthy but outside the candidates, keeps the
// unfiltered fallback.
func (a *Application) filterEndpointsByCapabilities(endpoints []*domain.Endpoint, profile *domain.RequestProfile, logger logger.StyledLogger) ([]*domain.Endpoint, *domain.ModelRoutingDecision) {
	if profile.ModelCapabilities == nil {
		return endpoints, nil
	}

	requiredCapabilities := a.extractRequiredCapabilities(profile.ModelCapabilities)
	if len(requiredCapabilities) == 0 {
		return endpoints, nil
	}

	capableModels := a.findCapableModels(requiredCapabilities, logger)
	if len(capableModels) == 0 {
		logger.Warn("No models found with required capabilities",
			"model", profile.ModelName,
			"capabilities", requiredCapabilities)
		return endpoints, nil
	}

	// decide the refusal first: the filter below warns about falling back unfiltered, which
	// is wrong (and one unsampled line per request) when the outcome is a refusal
	if refusal := a.capabilityRefusalFor(endpoints, capableModels, profile, requiredCapabilities, logger); refusal != nil {
		return []*domain.Endpoint{}, refusal
	}
	return a.filterEndpointsByCapableModels(endpoints, capableModels, requiredCapabilities, logger), nil
}

// capabilityRefusalFor returns the capability_unavailable decision when none of candidates
// hosts a capable model and every capable host the request could be sent to is unhealthy;
// otherwise nil. Capable hosts of a type the request can't use (an Ollama embedder for a
// TEI-only /embed) are ignored: they can never be candidates, so letting them veto the refusal
// would send the request to hosts of the wrong kind.
func (a *Application) capabilityRefusalFor(candidates []*domain.Endpoint, capableModels map[string]bool, profile *domain.RequestProfile, requiredCapabilities []string, logger logger.StyledLogger) *domain.ModelRoutingDecision {
	if anyCapableHost(candidates, capableModels) {
		return nil
	}
	servable := a.servableCapableHosts(capableModels, profile)
	if len(servable) == 0 || !a.allCapableHostsUnhealthy(profileContext(profile), servable) {
		return nil
	}
	// Debug, not Warn: the "Request rejected" line already records routing_reason=capability_unavailable,
	// and a client retrying while the backend is down would otherwise log a Warn per request.
	logger.Debug("Models with the required capabilities exist but none are on a healthy endpoint",
		"capabilities", requiredCapabilities,
		"capable_endpoints", len(capableModels))
	return ports.NewRoutingDecision(constants.RoutingStrategyCapability, ports.RoutingActionRejected,
		constants.RoutingReasonCapabilityUnavailable)
}

// capabilityRefusal is the refusal check for callers with no candidate endpoints left, such
// as a provider route whose provider type has no routable host. A model-less request that
// needs a capability only a downed host has is refused here rather than masked as a 404.
func (a *Application) capabilityRefusal(profile *domain.RequestProfile, logger logger.StyledLogger) *domain.ModelRoutingDecision {
	if profile == nil || profile.ModelName != "" || profile.ModelCapabilities == nil || a.modelRegistry == nil {
		return nil
	}
	required := a.extractRequiredCapabilities(profile.ModelCapabilities)
	if len(required) == 0 {
		return nil
	}
	capableModels := a.findCapableModels(required, logger)
	if len(capableModels) == 0 {
		return nil
	}
	return a.capabilityRefusalFor(nil, capableModels, profile, required, logger)
}

// servableCapableHosts narrows capableModels to known hosts whose type the request can be
// sent to. When endpoint state can't be read the result is empty, which keeps the fallback
// rather than refusing on a guess.
func (a *Application) servableCapableHosts(capableModels map[string]bool, profile *domain.RequestProfile) map[string]bool {
	servable := make(map[string]bool, len(capableModels))
	if a.discoveryService == nil || profile == nil {
		return servable
	}
	all, err := a.discoveryService.GetEndpoints(profileContext(profile))
	if err != nil {
		return servable
	}
	// provider routes confine candidates to the provider's types, so judge the same set
	scope := &domain.RequestProfile{SupportedBy: profile.ProviderScope}
	for _, ep := range domain.AllowedEndpoints(profileContext(profile), all) {
		if capableModels[ep.GetURLString()] && profile.IsCompatibleWith(NormaliseProviderType(ep.Type)) && scope.IsCompatibleWith(NormaliseProviderType(ep.Type)) {
			servable[ep.GetURLString()] = true
		}
	}
	return servable
}

// anyCapableHost reports whether any of endpoints serves a capable model.
func anyCapableHost(endpoints []*domain.Endpoint, capableModels map[string]bool) bool {
	for _, endpoint := range endpoints {
		if capableModels[endpoint.GetURLString()] {
			return true
		}
	}
	return false
}

// allCapableHostsUnhealthy reports whether no host serving a capable model is healthy. The
// registry keeps a model's source endpoints while the host is down, so the capable set still
// names hosts the healthy list no longer contains. "Healthy" is the same list the candidates
// come from (Busy hosts are excluded and never receive proxied traffic), so a Busy capable
// host counts as down. When health cannot be read the answer is no, which keeps the old
// fallback rather than refusing on a guess.
func (a *Application) allCapableHostsUnhealthy(ctx context.Context, capableModels map[string]bool) bool {
	if a.discoveryService == nil {
		return false
	}
	healthy, err := a.discoveryService.GetHealthyEndpoints(ctx)
	if err != nil {
		return false
	}
	return !anyCapableHost(domain.AllowedEndpoints(ctx, healthy), capableModels)
}

func (a *Application) extractRequiredCapabilities(caps *domain.ModelCapabilities) []string {
	requiredCapabilities := make([]string, 0, 7)

	if caps.VisionUnderstanding {
		requiredCapabilities = append(requiredCapabilities, "vision")
	}
	if caps.FunctionCalling {
		requiredCapabilities = append(requiredCapabilities, "function_calling")
	}
	if caps.Embeddings {
		requiredCapabilities = append(requiredCapabilities, "embeddings")
	}
	if caps.Rerank {
		requiredCapabilities = append(requiredCapabilities, "rerank")
	}
	if caps.Classification {
		requiredCapabilities = append(requiredCapabilities, "classification")
	}
	if caps.CodeGeneration {
		requiredCapabilities = append(requiredCapabilities, "code")
	}

	return requiredCapabilities
}

// finds endpoints hosting at least one single model that has ALL required
// capabilities (intersection is per model, not per endpoint, so an endpoint
// with a vision model and a separate tools model doesn't satisfy both).
// uses nil return to signal "no capability support" vs empty map for "no matches"
func (a *Application) findCapableModels(requiredCapabilities []string, logger logger.StyledLogger) map[string]bool {
	capable := a.modelsCapableOf(requiredCapabilities, logger)
	if capable == nil {
		return nil
	}
	capableEndpoints := make(map[string]bool)
	for _, model := range capable {
		for _, sourceEndpoint := range model.SourceEndpoints {
			capableEndpoints[sourceEndpoint.EndpointURL] = true
		}
	}
	return capableEndpoints
}

// modelsCapableOf returns the models with all capabilities by their ID, or nil if the registry
// knows none with any of them.
func (a *Application) modelsCapableOf(requiredCapabilities []string, logger logger.StyledLogger) map[string]*domain.UnifiedModel {
	ctx := context.Background()
	hasCapabilitySupport := false
	var capableByID map[string]*domain.UnifiedModel

	for _, capability := range requiredCapabilities {
		models, err := a.modelRegistry.GetModelsByCapability(ctx, capability)
		if err != nil {
			logger.Warn("Failed to get models by capability",
				"capability", capability,
				"error", err)
			continue
		}

		if len(models) > 0 {
			hasCapabilitySupport = true
		}

		next := make(map[string]*domain.UnifiedModel, len(models))
		for _, model := range models {
			if capableByID == nil || capableByID[model.ID] != nil {
				next[model.ID] = model
			}
		}
		capableByID = next
	}

	// nil means "don't filter", empty map means "no matches found"
	if !hasCapabilitySupport {
		return nil
	}
	return capableByID
}

func (a *Application) filterEndpointsByCapableModels(endpoints []*domain.Endpoint, capableModels map[string]bool, requiredCapabilities []string, logger logger.StyledLogger) []*domain.Endpoint {
	// nil check differentiates "no capability support" from "no matches"
	if capableModels == nil {
		logger.Debug("Registry doesn't support capability queries, skipping capability filtering",
			"capabilities", requiredCapabilities)
		return endpoints
	}

	capableEndpoints := make([]*domain.Endpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if capableModels[endpoint.GetURLString()] {
			capableEndpoints = append(capableEndpoints, endpoint)
		}
	}

	if len(capableEndpoints) == 0 {
		logger.Warn("No endpoints have models with required capabilities, using unfiltered",
			"capabilities", requiredCapabilities,
			"available_endpoints", len(endpoints))
		return endpoints
	}

	logger.Debug("Filtered endpoints by capabilities",
		"capabilities", requiredCapabilities,
		"capable_count", len(capableEndpoints),
		"total_count", len(endpoints))

	return capableEndpoints
}
