package health

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pterm/pterm"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

const (
	DefaultConcurrentChecks        = 5
	DefaultHealthCheckInterval     = 30 * time.Second
	DefaultRecoveryCallbackTimeout = 10 * time.Second
)

type HTTPHealthChecker struct {
	repository        domain.EndpointRepository
	logger            logger.StyledLogger
	recoveryCallback  RecoveryCallback
	unhealthyCallback UnhealthyCallback
	healthClient      *HealthClient
	ticker            *time.Ticker
	stopCh            chan struct{}
	// inFlight and checkSlots outlive a single tick: ticks do not wait for the
	// checks they start, so both limits have to hold across overlapping ticks.
	inFlight     *xsync.Map[string, struct{}]
	checkSlots   chan struct{}
	tickInterval time.Duration
	isRunning    atomic.Bool
}

func NewHTTPHealthChecker(repository domain.EndpointRepository, logger logger.StyledLogger, client HTTPClient) *HTTPHealthChecker {
	return &HTTPHealthChecker{
		healthClient:     NewHealthClient(client),
		repository:       repository,
		logger:           logger,
		stopCh:           make(chan struct{}),
		recoveryCallback: NoOpRecoveryCallback{},
		inFlight:         xsync.NewMap[string, struct{}](),
		checkSlots:       make(chan struct{}, DefaultConcurrentChecks),
		tickInterval:     DefaultHealthCheckInterval,
	}
}

// SetTickInterval changes how often the scheduler looks for endpoints that are
// due a check. It bounds detection latency, since an endpoint's own
// check_interval only takes effect at the next tick. Call before StartChecking.
func (c *HTTPHealthChecker) SetTickInterval(interval time.Duration) {
	if interval > 0 {
		c.tickInterval = interval
	}
}

// SetRecoveryCallback sets the callback to be invoked when an endpoint recovers
func (c *HTTPHealthChecker) SetRecoveryCallback(callback RecoveryCallback) {
	if callback != nil {
		c.recoveryCallback = callback
	}
}

// SetUnhealthyCallback sets the callback to be invoked when an endpoint transitions to an unhealthy state.
func (c *HTTPHealthChecker) SetUnhealthyCallback(callback UnhealthyCallback) {
	if callback != nil {
		c.unhealthyCallback = callback
	}
}

func NewHTTPHealthCheckerWithDefaults(repository domain.EndpointRepository, logger logger.StyledLogger) *HTTPHealthChecker {
	// We want to enable connection pooling and reuse with some sane defaults
	// Probes carry the endpoint's auth headers, so the client comes from the shared
	// backend constructor: no environment proxy and no cross-origin redirects.
	// Per-probe timeouts are already enforced by the CheckTimeout context in
	// performSingleCheck; the header timeout is a backstop against backends that
	// accept the TCP connection but then never send a response header.
	client := factory.NewBackendHTTPClient(factory.BackendClientOptions{
		Timeout:               DefaultHealthCheckerTimeout,
		MaxIdleConns:          10,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: DefaultHealthCheckerResponseHeaderTimeout,
	})
	return NewHTTPHealthChecker(repository, logger, client)
}

func (c *HTTPHealthChecker) Check(ctx context.Context, endpoint *domain.Endpoint) (domain.HealthCheckResult, error) {
	// Add timeout protection for individual checks
	checkCtx, cancel := context.WithTimeout(ctx, endpoint.CheckTimeout*2) // Give extra time for retries
	defer cancel()

	return c.healthClient.Check(checkCtx, endpoint)
}

func (c *HTTPHealthChecker) StartChecking(ctx context.Context) error {
	if c.isRunning.Load() {
		return nil
	}

	endpoints, err := c.repository.GetAll(ctx)
	if err != nil {
		return domain.NewEndpointError("start_health_checking", "repository",
			fmt.Errorf("failed to get endpoints for health checking: %w", err))
	}

	c.logger.Info("Starting Health Checker Service", "tick_interval", c.tickInterval, "endpoints", len(endpoints))

	c.isRunning.Store(true)

	c.ticker = time.NewTicker(c.tickInterval)
	go c.healthCheckLoop(ctx)

	return nil
}

func (c *HTTPHealthChecker) StopChecking(ctx context.Context) error {
	// CAS from true→false is the single guard; concurrent callers that lose the
	// race see false and return early without touching stopCh.
	if !c.isRunning.CompareAndSwap(true, false) {
		return nil
	}

	if c.ticker != nil {
		c.ticker.Stop()
	}

	close(c.stopCh)

	return nil
}

func (c *HTTPHealthChecker) healthCheckLoop(ctx context.Context) {
	// Function-level safety net: if something truly unrecoverable escapes the
	// per-tick inner recover, mark isRunning false so StartChecking can restart.
	defer func() {
		if c.ticker != nil {
			c.ticker.Stop()
		}
		if r := recover(); r != nil {
			c.logger.Error("Health check loop exited unexpectedly", "panic", r)
			c.isRunning.Store(false)
		}
	}()

	// Cancels in-flight checks however the loop ends, including via stopCh.
	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()

	for {
		select {
		case <-ctx.Done():
			c.logger.Debug("Health check loop stopping due to context cancellation")
			return
		case <-c.stopCh:
			c.logger.Debug("Health check loop stopping due to stop signal")
			return
		case <-c.ticker.C:
			// Not awaited: a dead host takes its full check_timeout to fail, and
			// waiting for it would delay noticing that another host has gone.
			go c.runTick(loopCtx)
		}
	}
}

// runTick runs one scheduling pass with its own recover, so a panic costs that
// pass only and the loop keeps ticking.
func (c *HTTPHealthChecker) runTick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("Health check tick panic recovered, loop continues",
				"panic", r)
		}
	}()
	c.performHealthChecks(ctx)
}

func (c *HTTPHealthChecker) performHealthChecks(ctx context.Context) {
	endpoints, err := c.repository.GetAll(ctx)
	if err != nil {
		c.logger.Error("Failed to get endpoints for health checking",
			"error", domain.NewEndpointError("get_endpoints", "repository", err))
		return
	}

	now := time.Now()
	var wg sync.WaitGroup

	endpointsToCheck := make([]*domain.Endpoint, 0, len(endpoints))

	// Filter endpoints that are due for checking.
	// Skip endpoints still inside a rate-limit window; hammering a throttled backend
	// will not make it respond faster and wastes quota.
	for _, endpoint := range endpoints {
		if now.Before(endpoint.NextCheckTime) {
			continue
		}
		if !endpoint.RateLimitedUntil.IsZero() && now.Before(endpoint.RateLimitedUntil) {
			continue
		}
		endpointsToCheck = append(endpointsToCheck, endpoint)
	}

	if len(endpointsToCheck) == 0 {
		return
	}

	c.logger.Debug("Performing health checks", "endpoints_to_check", len(endpointsToCheck))

	for _, endpoint := range endpointsToCheck {
		wg.Go(func() { c.checkWithSlot(ctx, endpoint, c.checkSlots) })
	}

	wg.Wait()
}

// checkWithSlot checks an endpoint once a slot is free. It does nothing if that
// endpoint already has a check queued or running: a second one would race the
// first to write its status. The claim comes before the slot so that a backlog
// cannot queue the same endpoint again on every tick.
func (c *HTTPHealthChecker) checkWithSlot(ctx context.Context, endpoint *domain.Endpoint, slots chan struct{}) {
	key := endpoint.GetURLString()
	if _, busy := c.inFlight.LoadOrStore(key, struct{}{}); busy {
		return
	}
	defer c.inFlight.Delete(key)

	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return
	}

	// While this waited, a request may have found the host dead. Judged by the old copy, that
	// would be undone as a first missed check.
	if endpoint = c.currentState(ctx, key); endpoint != nil {
		c.checkEndpointSafely(ctx, endpoint)
	}
}

// currentState reads an endpoint again, or returns nil if there is none with that URL.
func (c *HTTPHealthChecker) currentState(ctx context.Context, endpointURL string) *domain.Endpoint {
	endpoints, err := c.repository.GetAll(ctx)
	if err != nil {
		c.logger.Error("Failed to read an endpoint for its health check", "url", endpointURL, "error", err)
		return nil
	}
	for _, endpoint := range endpoints {
		if endpoint.GetURLString() == endpointURL {
			return endpoint
		}
	}
	return nil
}

func (c *HTTPHealthChecker) checkEndpointSafely(ctx context.Context, endpoint *domain.Endpoint) {
	// Panic recovery for individual endpoint checks
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("Health check panic recovered for endpoint",
				"endpoint", endpoint.Name,
				"url", endpoint.GetURLString(),
				"panic", r)
		}
	}()

	c.checkEndpoint(ctx, endpoint)
}

func (c *HTTPHealthChecker) checkEndpoint(ctx context.Context, endpoint *domain.Endpoint) {
	now := time.Now()
	result, err := c.healthClient.Check(ctx, endpoint)

	// A check cut short by shutdown says nothing about the endpoint.
	if err != nil && ctx.Err() != nil {
		return
	}

	oldStatus := endpoint.Status
	newStatus := result.Status
	statusChanged := oldStatus != newStatus

	endpointCopy := *endpoint
	endpointCopy.Status = newStatus
	endpointCopy.LastChecked = now
	endpointCopy.LastLatency = result.Latency

	// Persist the rate-limit window so the scheduler can skip this endpoint until
	// the backend is ready to serve probes again.
	if !result.RateLimitedUntil.IsZero() {
		endpointCopy.RateLimitedUntil = result.RateLimitedUntil
	} else {
		endpointCopy.RateLimitedUntil = time.Time{} // clear on non-429 responses
	}

	if toleratesMiss(endpoint, &result) {
		c.logger.Debug("Health check missed, endpoint stays in use",
			"endpoint", endpoint.Name, "missed", endpoint.ConsecutiveFailures+1, "offline_after", endpoint.OfflineAfter, "error", err)
		endpointCopy.Status = oldStatus
		endpointCopy.ConsecutiveFailures++
		endpointCopy.NextCheckTime = now.Add(endpoint.CheckInterval)
		if c.store(ctx, &endpointCopy) {
			endpoint.Availability.NoteCheck(false, true)
		}
		return
	}

	isSuccess := result.Status == domain.StatusHealthy
	noteRecovery(endpoint, isSuccess, now)
	nextInterval, newMultiplier := calculateBackoff(&endpointCopy, keepsPace(endpoint, &result))

	if !isSuccess {
		endpointCopy.ConsecutiveFailures++
		endpointCopy.BackoffMultiplier = newMultiplier
	} else {
		endpointCopy.ConsecutiveFailures = 0
		endpointCopy.BackoffMultiplier = 1
	}

	endpointCopy.NextCheckTime = now.Add(nextInterval)

	// Check if endpoint still exists before updating
	if !c.repository.Exists(ctx, endpoint.URL) {
		c.logger.Debug("Endpoint removed from configuration, stopping health checks",
			"endpoint", endpoint.GetURLString())
		return
	}

	if !c.store(ctx, &endpointCopy) {
		return
	}
	gone := endpoint.Availability.NoteCheck(newStatus.IsRoutable(), newStatus.IsRoutable())

	// Trigger recovery callback if endpoint recovered (transitioned to healthy from unhealthy)
	if statusChanged && newStatus == domain.StatusHealthy && oldStatus != domain.StatusUnknown {
		c.logger.Info("Endpoint recovered, triggering model discovery refresh",
			"endpoint", endpoint.Name,
			"was", oldStatus.String())

		if c.recoveryCallback != nil {
			// we exec recovery callback asynchronously to avoid blocking health checks
			go func(ep domain.Endpoint) {
				callbackCtx, cancel := context.WithTimeout(context.Background(), DefaultRecoveryCallbackTimeout)
				defer cancel()

				callbackErr := c.recoveryCallback.OnEndpointRecovered(callbackCtx, &ep)

				if callbackErr != nil {
					if errors.Is(callbackErr, context.DeadlineExceeded) {
						c.logger.Warn("Recovery callback timed out",
							"endpoint", ep.Name,
							"timeout", DefaultRecoveryCallbackTimeout)
					} else {
						c.logger.Warn("Failed to execute recovery callback",
							"endpoint", ep.Name,
							"error", callbackErr)
					}
				} else {
					c.logger.Debug("Recovery callback completed successfully",
						"endpoint", ep.Name)
				}
			}(endpointCopy)
		}
	}

	// Not when it goes out of use: that may be over before the next check, and its chats would
	// have lost their place for nothing.
	if gone && c.unhealthyCallback != nil {
		go func(ep domain.Endpoint) {
			callbackCtx, cancel := context.WithTimeout(context.Background(), DefaultRecoveryCallbackTimeout)
			defer cancel()
			c.unhealthyCallback.OnEndpointUnhealthy(callbackCtx, &ep)
		}(endpointCopy)
	}

	c.logHealthCheckResult(endpoint, oldStatus, newStatus, statusChanged, result, nextInterval, err)
}

// store records what a check found, and reports whether it counts.
func (c *HTTPHealthChecker) store(ctx context.Context, checked *domain.Endpoint) bool {
	err := c.repository.UpdateEndpoint(ctx, checked)
	switch {
	case checked.Availability.Removed():
		c.logger.Debug("Health check left out, the endpoint has been removed", "endpoint", checked.Name)
	case errors.Is(err, domain.ErrOutdatedCheck):
		c.logger.Debug("Health check left out, something newer is known", "endpoint", checked.Name, "found", checked.Status.String())
	case err != nil:
		c.logger.Error("Failed to update endpoint", "error", domain.NewEndpointError("update_endpoint", checked.GetURLString(), err))
	}
	return err == nil
}

// noteRecovery tells those who wait for endpoint that a check begun at the given time was
// answered, if the last one was not.
func noteRecovery(endpoint *domain.Endpoint, answered bool, began time.Time) {
	missed := endpoint.ConsecutiveFailures > 0 || !endpoint.Status.IsRoutable()
	if answered && missed && endpoint.Status != domain.StatusUnknown {
		endpoint.Availability.NoteRecovered(began)
	}
}

// toleratesMiss reports whether a failed check still leaves the endpoint in use, because
// fewer than offline_after have failed in a row, or because it is loading a model that Olla
// asked it for. A refused credential is not a miss. Neither is a refused connection: a host
// that is only busy or hard to reach does not answer that its port is closed.
func toleratesMiss(endpoint *domain.Endpoint, result *domain.HealthCheckResult) bool {
	if (result.Status != domain.StatusOffline && result.Status != domain.StatusUnhealthy) || !endpoint.Status.IsRoutable() {
		return false
	}
	return endpoint.Availability.Swapping() ||
		endpoint.ConsecutiveFailures+1 < endpoint.OfflineAfter && !errors.Is(result.Error, syscall.ECONNREFUSED)
}

func (c *HTTPHealthChecker) logHealthCheckResult(
	endpoint *domain.Endpoint,
	oldStatus, newStatus domain.EndpointStatus,
	statusChanged bool,
	result domain.HealthCheckResult,
	nextInterval time.Duration,
	checkErr error,
) {
	switch {
	case statusChanged:
		switch {
		case oldStatus == domain.StatusUnknown && newStatus == domain.StatusHealthy:
			c.logger.InfoHealthStatus("Endpoint initial status:",
				endpoint.Name,
				newStatus,
				"latency", result.Latency,
				"next_check_in", nextInterval)

		case oldStatus == domain.StatusUnknown:
			// Initial discovery of unhealthy endpoint
			detailedArgs := make([]any, 0, 8)
			detailedArgs = append(detailedArgs,
				"endpoint_url", endpoint.GetURLString(),
				"status_code", result.StatusCode,
				"error_type", result.ErrorType,
			)
			if checkErr != nil {
				if healthCheckErr, ok := errors.AsType[*domain.HealthCheckError](checkErr); ok {
					detailedArgs = append(detailedArgs, "check_error", healthCheckErr.Error())
				} else {
					detailedArgs = append(detailedArgs, "check_error", checkErr.Error())
				}
			}
			c.logger.WarnWithContext("Endpoint discovered offline:", endpoint.Name, logger.LogContext{
				UserArgs: []any{
					"status", newStatus.String(),
					"latency", result.Latency,
					"next_check_in", nextInterval,
				},
				DetailedArgs: detailedArgs,
			})

		case newStatus == domain.StatusHealthy:
			c.logger.InfoHealthStatus("Endpoint recovered:",
				endpoint.Name,
				newStatus,
				"was", oldStatus.String(),
				"latency", result.Latency,
				"next_check_in", nextInterval)

		default:
			// Status changed to unhealthy
			detailedArgs := make([]any, 0, 8)
			detailedArgs = append(detailedArgs,
				"endpoint_url", endpoint.GetURLString(),
				"status_code", result.StatusCode,
				"error_type", result.ErrorType,
			)
			if checkErr != nil {
				if healthCheckErr, ok := errors.AsType[*domain.HealthCheckError](checkErr); ok {
					detailedArgs = append(detailedArgs, "check_error", healthCheckErr.Error())
				} else {
					detailedArgs = append(detailedArgs, "check_error", checkErr.Error())
				}
			}
			c.logger.WarnWithContext("Endpoint status changed:", endpoint.Name, logger.LogContext{
				UserArgs: []any{
					"status", newStatus.String(),
					"was", oldStatus.String(),
					"consecutive_failures", endpoint.ConsecutiveFailures + 1,
					"latency", result.Latency,
					"next_check_in", nextInterval,
				},
				DetailedArgs: detailedArgs,
			})
		}

	case checkErr != nil && endpoint.ConsecutiveFailures > 0 && endpoint.ConsecutiveFailures%5 == 0:
		// Log ongoing issues every 5th consecutive failure instead of time-based throttling
		// Pre-allocate with capacity for all fields including error
		detailedArgs := make([]any, 0, 8)
		detailedArgs = append(detailedArgs,
			"endpoint_url", endpoint.GetURLString(),
			"status_code", result.StatusCode,
			"error_type", result.ErrorType,
		)
		if healthCheckErr, ok := errors.AsType[*domain.HealthCheckError](checkErr); ok {
			detailedArgs = append(detailedArgs, "check_error", healthCheckErr.Error())
		} else {
			detailedArgs = append(detailedArgs, "check_error", checkErr.Error())
		}

		c.logger.WarnWithContext("Endpoint still having issues:", endpoint.Name, logger.LogContext{
			UserArgs: []any{
				"status", newStatus.String(),
				"consecutive_failures", endpoint.ConsecutiveFailures + 1,
				"next_check_in", nextInterval,
			},
			DetailedArgs: detailedArgs,
		})
	}
}

func (c *HTTPHealthChecker) GetSchedulerStats() map[string]any {
	running := c.isRunning.Load()

	if !running {
		return map[string]any{
			"isRunning": false,
		}
	}

	return map[string]any{
		"isRunning":      running,
		"check_interval": c.tickInterval.String(),
	}
}

func (c *HTTPHealthChecker) RunHealthCheck(ctx context.Context, initial bool) error {
	if !c.isRunning.Load() {
		return domain.NewEndpointError("run_health_check", "health_checker",
			errors.New("health checker is not running"))
	}

	endpoints, err := c.repository.GetAll(ctx)
	if err != nil {
		return domain.NewEndpointError("run_health_check", "repository",
			fmt.Errorf("failed to get endpoints: %w", err))
	}

	if initial {
		c.logger.Info("Initialising health checks", "endpoints", len(endpoints))
	} else {
		c.logger.Info("Running full health checks", "endpoints", len(endpoints))
	}

	c.logEndpointsTable(endpoints)

	// Use controlled concurrency for manual health checks too
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, 10) // Allow more concurrency for manual checks

	for _, endpoint := range endpoints {
		wg.Go(func() { c.checkWithSlot(ctx, endpoint, semaphore) })
	}

	wg.Wait()
	return nil
}

// CheckNow checks endpoint, whenever its next check would be, and returns when that is done.
// If it is being checked already, it does nothing.
func (c *HTTPHealthChecker) CheckNow(ctx context.Context, endpoint *domain.Endpoint) {
	c.checkWithSlot(ctx, endpoint, c.checkSlots)
}

// CheckFirst is CheckNow for when Olla starts. It waits for no slot, so that endpoints that
// do not answer hold up no other.
func (c *HTTPHealthChecker) CheckFirst(ctx context.Context, endpoint *domain.Endpoint) {
	c.checkWithSlot(ctx, endpoint, make(chan struct{}, 1))
}

// Announce lists the endpoints in the log before they are checked for the first time.
func (c *HTTPHealthChecker) Announce(endpoints []*domain.Endpoint) {
	c.logger.Info("Initialising health checks", "endpoints", len(endpoints))
	c.logEndpointsTable(endpoints)
}

func (c *HTTPHealthChecker) logEndpointsTable(endpoints []*domain.Endpoint) {
	if len(endpoints) == 0 {
		return
	}

	// Sort routes by registration priority
	type endpointEntry struct {
		url      string
		name     string
		kind     string
		health   string
		priority int
		interval int
		timeout  int
	}

	entries := make([]endpointEntry, 0, len(endpoints))
	for _, info := range endpoints {
		entries = append(entries, endpointEntry{
			url:      info.URL.String(),
			name:     info.Name,
			kind:     info.Type,
			health:   info.HealthCheckPathString,
			priority: info.Priority,
			interval: int(info.CheckInterval.Seconds()),
			timeout:  int(info.CheckTimeout.Seconds()),
		})
	}

	slices.SortFunc(entries, func(a, b endpointEntry) int {
		return cmp.Compare(b.priority, a.priority)
	})

	// Build table
	tableData := make([][]string, 0, len(entries)+1)
	tableData = append(tableData, []string{"PRI", "NAME", "TYPE", "URL", "HEALTH", "CHECK", "TIMEOUT"})

	for _, entry := range entries {
		tableData = append(tableData, []string{
			strconv.Itoa(entry.priority),
			entry.name,
			entry.kind,
			entry.url,
			entry.health,
			fmt.Sprintf("%ds", entry.interval),
			fmt.Sprintf("%ds", entry.timeout),
		})
	}

	c.logger.InfoWithCount("Registered endpoints", len(entries))
	// .WithHeaderStyle(c.logger.Theme.Accent)
	tableString, _ := pterm.DefaultTable.WithHasHeader().WithData(tableData).Srender()
	fmt.Print(tableString)
}
