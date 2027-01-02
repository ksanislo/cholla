package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/adapter/health"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util/statefolder"
)

// firstCheckPause is how long to wait for a health check that is being done already.
const firstCheckPause = 50 * time.Millisecond

const (
	// startWait is how long the start waits for endpoints to say what they have. Those that are
	// well have by then, and nobody notices so short a wait.
	startWait = 500 * time.Millisecond

	// firstLookFor is for how long after the start an endpoint that cannot be asked may have any
	// model. That is long enough for one that is being restarted as well. firstLookPause is
	// before the second try, and grows with each up to firstLookEvery, so that one that comes up
	// late in that minute is used as soon as one that comes up early.
	firstLookFor   = time.Minute
	firstLookPause = time.Second
	firstLookEvery = 3 * time.Second
)

// DiscoveryService orchestrates endpoint discovery, health monitoring, and model
// cataloguing. At the start it looks at all endpoints before the proxy accepts traffic, but waits
// only for a moment for those that do not answer.
type DiscoveryService struct {
	statsCollector ports.StatsCollector
	logger         logger.StyledLogger
	registry       domain.ModelRegistry
	endpointRepo   domain.EndpointRepository
	// running ends with the service.
	running        context.Context
	config         *config.DiscoveryConfig
	registryConfig *config.ModelRegistryConfig
	healthChecker  *health.HTTPHealthChecker
	statsService   *StatsService
	modelDiscovery *discovery.ModelDiscoveryService
	// staticRepo is endpointRepo as the one whose endpoints can be changed.
	staticRepo *discovery.StaticEndpointRepository
	// remembered is nil if nothing is to be kept on disk.
	remembered *discovery.Remembered
	// purgeDeadFn, when set, is called with the endpoints that are not dead
	// whenever a backend has died. Wired by the proxy layer so sticky
	// session entries for dead backends are evicted promptly rather than waiting for TTL.
	// Stored atomically because SetPurgeDeadEndpointsFn is called from the main goroutine
	// while the health-check goroutine may concurrently invoke the callback.
	purgeDeadFn atomic.Pointer[func([]*domain.Endpoint)]
	// askSoonFn, when set, is called with each endpoint that has just come up.
	askSoonFn  atomic.Pointer[func(*domain.Endpoint)]
	saves      sync.Mutex // held to use remembered
	saveFailed bool
}

// NewDiscoveryService creates a new discovery service
func NewDiscoveryService(
	config *config.DiscoveryConfig,
	registryConfig *config.ModelRegistryConfig,
	statsCollector ports.StatsCollector,
	logger logger.StyledLogger,
) *DiscoveryService {
	return &DiscoveryService{
		config:         config,
		registryConfig: registryConfig,
		statsCollector: statsCollector,
		logger:         logger,
	}
}

// Name returns the service name
func (s *DiscoveryService) Name() string {
	return "discovery"
}

// Start initialises discovery components
func (s *DiscoveryService) Start(ctx context.Context) error {
	s.logger.Info("Initialising discovery service")
	s.running = ctx

	if s.statsService != nil {
		collector, err := s.statsService.GetCollector()
		if err != nil {
			return fmt.Errorf("failed to get stats collector: %w", err)
		}
		s.statsCollector = collector
	}

	// Create model registry using factory with configuration
	if s.registryConfig == nil {
		// Fallback to default if no config provided
		s.registry = registry.NewMemoryModelRegistry(s.logger)
	} else {
		registryConfig := registry.RegistryConfig{
			Type:            s.registryConfig.Type,
			EnableUnifier:   s.registryConfig.EnableUnifier,
			UnificationConf: &s.registryConfig.Unification,
			// Routing strategy must be forwarded so the configured type (strict,
			// optimistic, discovery) takes effect. Without this, registries fall
			// back to strict regardless of what the operator configured.
			RoutingStrategy: &s.registryConfig.RoutingStrategy,
			Discovery:       s,
		}
		var err error
		s.registry, err = registry.NewModelRegistry(registryConfig, s.logger)
		if err != nil {
			return fmt.Errorf("failed to create model registry: %w", err)
		}
	}

	switch s.config.Type {
	case "static":
		staticRepo := discovery.NewStaticEndpointRepository()
		staticRepo.SetLogger(s.logger)
		if err := staticRepo.LoadFromConfig(ctx, s.config.Static.Endpoints); err != nil {
			return fmt.Errorf("failed to load endpoints from config: %w", err)
		}
		s.endpointRepo, s.staticRepo = staticRepo, staticRepo
	default:
		return fmt.Errorf("unsupported discovery type: %s", s.config.Type)
	}

	s.healthChecker = health.NewHTTPHealthCheckerWithDefaults(s.endpointRepo, s.logger)
	s.healthChecker.SetTickInterval(s.config.HealthTickInterval)

	// Purge sticky session entries for any backend that stays offline. The purgeFn is
	// nil when sticky sessions are disabled, making this callback a cheap no-op then.
	s.healthChecker.SetUnhealthyCallback(health.UnhealthyCallbackFunc(func(ctx context.Context, _ *domain.Endpoint) {
		fn := s.purgeDeadFn.Load()
		if fn == nil {
			return
		}
		// Without the client: its view would read as every other endpoint being down. One that
		// is paused or only briefly out is not dead either, and keeps its chats.
		endpoints, err := s.endpointRepo.GetAll(domain.WithClient(ctx, nil))
		if err != nil {
			s.logger.Warn("Failed to fetch endpoints for sticky session purge", "error", err)
			return
		}
		(*fn)(slices.DeleteFunc(endpoints, func(e *domain.Endpoint) bool { return e.Availability.Gone() }))
	}))

	endpoints, err := s.endpointRepo.GetAll(ctx)
	if err != nil {
		return fmt.Errorf("failed to get endpoints: %w", err)
	}

	for _, endpoint := range endpoints {
		s.logger.Info("Endpoint registered",
			"name", endpoint.Name,
			"url", endpoint.URLString,
			"priority", endpoint.Priority)
	}

	if s.config.ModelDiscovery.Enabled {
		httpClient := newDiscoveryHTTPClient(s.config.ModelDiscovery.Timeout)
		profileFactory, err := profile.NewFactoryWithDefaults()
		if err != nil {
			return fmt.Errorf("failed to create profile factory: %w", err)
		}
		client := discovery.NewHTTPModelDiscoveryClient(profileFactory, s.logger, httpClient)
		discoveryConfig := discovery.DiscoveryConfig{
			Interval:          s.config.ModelDiscovery.Interval,
			Timeout:           s.config.ModelDiscovery.Timeout,
			ConcurrentWorkers: s.config.ModelDiscovery.ConcurrentWorkers,
			RetryAttempts:     s.config.ModelDiscovery.RetryAttempts,
			RetryBackoff:      s.config.ModelDiscovery.RetryBackoff,
		}
		s.modelDiscovery = discovery.NewModelDiscoveryService(client, s.endpointRepo, s.registry, discoveryConfig, s.logger)

		// Set up recovery callback to trigger model discovery when endpoints recover
		s.healthChecker.SetRecoveryCallback(health.RecoveryCallbackFunc(func(ctx context.Context, endpoint *domain.Endpoint) error {
			s.logger.Info("Triggering model discovery for recovered endpoint",
				"endpoint", endpoint.Name,
				"url", endpoint.GetURLString())

			s.askSoon(endpoint)

			// Discover models for the recovered endpoint
			if err := s.modelDiscovery.DiscoverEndpoint(ctx, endpoint); err != nil {
				s.logger.Warn("Failed to discover models for recovered endpoint",
					"endpoint", endpoint.Name,
					"error", err)
				return err
			}

			s.logger.Info("Successfully refreshed models for recovered endpoint",
				"endpoint", endpoint.Name)
			return nil
		}))

		if err := s.modelDiscovery.Start(ctx); err != nil {
			return fmt.Errorf("failed to start model discovery: %w", err)
		}
		for _, endpoint := range endpoints {
			endpoint.Availability.AwaitFirstLook()
			if endpoint.LoadedModelsFormat == domain.LoadedModelsSaguaro {
				endpoint.Availability.AwaitChats()
			}
		}
		s.recallModels(ctx, endpoints)
	}

	if err := s.healthChecker.StartChecking(ctx); err != nil {
		return fmt.Errorf("failed to start health checker: %w", err)
	}
	s.lookAtAll(endpoints)

	s.logger.Info("Discovery service initialised",
		"type", s.config.Type,
		"endpoints", len(endpoints))

	return nil
}

// SetStateFolder says where to remember which models each endpoint has. Call it before Start.
func (s *DiscoveryService) SetStateFolder(folder *statefolder.Lock) {
	s.remembered = discovery.NewRemembered(folder)
}

// rememberEvery is between two looks whether what the endpoints list has changed.
const rememberEvery = 15 * time.Second

// recallModels tells what the endpoints had before the start, and keeps that up to date.
func (s *DiscoveryService) recallModels(ctx context.Context, endpoints []*domain.Endpoint) {
	if s.remembered == nil {
		return
	}
	switch err := s.remembered.Restore(ctx, s.modelDiscovery, endpoints); {
	case errors.Is(err, statefolder.ErrInUse):
		s.logger.Warn("Another Olla uses the folder of the history, so this one only reads there which models the endpoints had, and saves nothing until the other one has ended. Give each a history_folder of its own")
	case err != nil:
		s.logger.Warn("Cannot read which models the endpoints had, so those of endpoints that are off are not known", "error", err)
	}
	go func() {
		tick := time.NewTicker(rememberEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				s.saveModels(ctx)
			}
		}
	}()
}

func (s *DiscoveryService) saveModels(ctx context.Context) {
	if s.remembered == nil || s.modelDiscovery == nil {
		return
	}
	endpoints, err := s.endpointRepo.GetAll(domain.WithClient(ctx, nil))
	if err != nil {
		return
	}
	s.saves.Lock()
	defer s.saves.Unlock()
	err = s.remembered.Save(s.modelDiscovery, endpoints)
	if err != nil && !s.saveFailed {
		s.logger.Warn("Cannot save which models the endpoints have, so after a restart those of endpoints that are off are not known", "error", err)
	}
	s.saveFailed = err != nil
}

// lookAtAll has every endpoint checked and asked for its models, each on its own. It returns when
// that is done, or after startWait: one that is away or slow must not keep requests from the
// others. What is not known by then is looked at in the background.
func (s *DiscoveryService) lookAtAll(endpoints []*domain.Endpoint) {
	s.healthChecker.Announce(endpoints)
	var looks sync.WaitGroup
	for _, endpoint := range endpoints {
		looks.Go(func() { s.lookFirst(endpoint) })
	}
	all := make(chan struct{})
	go func() {
		looks.Wait()
		close(all)
	}()
	late := time.NewTimer(startWait)
	defer late.Stop()
	select {
	case <-all:
	case <-late.C:
		var names []string
		for _, endpoint := range endpoints {
			if endpoint.Availability.FirstLookPending() {
				names = append(names, endpoint.Name)
			}
		}
		slices.Sort(names)
		s.logger.Warn("Starting without all endpoints, the others are still being asked", "waiting_for", names)
	case <-s.running.Done():
	}
}

// lookFirst checks endpoint and asks it for its models. It returns after the first try. If that
// has failed, others follow in the background, and until one has worked or firstLookFor is
// over, a model that no host has may be on this one.
func (s *DiscoveryService) lookFirst(endpoint *domain.Endpoint) {
	checked := s.firstCheck(endpoint, s.healthChecker.CheckFirst)
	if checked == nil || s.modelDiscovery == nil {
		endpoint.Availability.FirstLookDone()
		return
	}
	failed := 0
	if checked.Status == domain.StatusHealthy {
		s.askSoon(checked)
	}
	if checked.Status == domain.StatusHealthy && !s.askFirst(checked, &failed) {
		return
	}
	go s.lookAgain(endpoint, failed)
}

// askFirst asks endpoint for its models and reports whether it is worth trying again.
func (s *DiscoveryService) askFirst(endpoint *domain.Endpoint, failed *int) (again bool) {
	err := s.modelDiscovery.DiscoverEndpoint(s.running, endpoint)
	if err == nil {
		return false
	}
	*failed++
	s.logger.Warn("Failed to discover models at the start", "endpoint", endpoint.Name, "error", err)
	if !discovery.IsRecoverable(err) {
		endpoint.Availability.FirstLookDone()
		return false
	}
	return true
}

// lookAgain goes on with an endpoint that could not be asked at the start. The schedule of the
// health checks is no help there, since its next turn may be half a minute away.
func (s *DiscoveryService) lookAgain(endpoint *domain.Endpoint, failed int) {
	defer endpoint.Availability.FirstLookDone()
	ends := time.After(firstLookFor)
	for pause := firstLookPause; ; pause = min(pause+time.Second, firstLookEvery) {
		select {
		case <-s.running.Done():
			return
		case <-ends:
			return
		case <-time.After(pause):
		}
		before := s.present(endpoint)
		if before == nil || !endpoint.Availability.FirstLookPending() {
			return
		}
		switch {
		case before.Status != domain.StatusHealthy:
			s.healthChecker.CheckFirst(s.running, before) // and if it is up again, it is asked because of that
		case failed < discovery.MaxConsecutiveFailures-1: // one more would pause the regular ones
			if !s.askFirst(before, &failed) {
				return
			}
		}
	}
}

// present returns endpoint as it is now, or nil if it is gone.
func (s *DiscoveryService) present(endpoint *domain.Endpoint) *domain.Endpoint {
	endpoints, err := s.endpointRepo.GetAll(s.running)
	if err != nil {
		return nil
	}
	if i := slices.IndexFunc(endpoints, func(e *domain.Endpoint) bool { return e.Availability == endpoint.Availability }); i >= 0 {
		return endpoints[i]
	}
	return nil
}

// PrepareEndpoints checks other endpoints and works out what differs from the present ones.
func (s *DiscoveryService) PrepareEndpoints(ctx context.Context, endpoints []config.EndpointConfig, generation uint64) (*discovery.EndpointChange, error) {
	if s.staticRepo == nil {
		return nil, errors.New("endpoint repository not initialised")
	}
	return s.staticRepo.Prepare(ctx, endpoints, generation)
}

// MembersChanged has added and changed endpoints checked at once and asks the new ones for
// their models, as at the start but in the background: one may be down.
func (s *DiscoveryService) MembersChanged(change *discovery.EndpointChange) {
	if s.modelDiscovery != nil {
		s.modelDiscovery.MembersChanged(s.running, change)
	}
	for _, endpoint := range change.Changed {
		go s.healthChecker.CheckNow(s.running, endpoint)
	}
	for _, endpoint := range change.Added {
		go func() {
			defer endpoint.Availability.FirstLookDone()
			checked := s.firstCheck(endpoint, s.healthChecker.CheckNow)
			if checked == nil || checked.Status != domain.StatusHealthy || s.modelDiscovery == nil {
				return // it is asked when it comes up
			}
			if err := s.modelDiscovery.DiscoverEndpoint(s.running, checked); err != nil {
				s.logger.Warn("Failed to discover models for an added endpoint", "endpoint", endpoint.Name, "error", err)
			}
		}()
	}
}

// firstCheck returns endpoint after its first health check, or nil if it is gone by then.
func (s *DiscoveryService) firstCheck(endpoint *domain.Endpoint, check func(context.Context, *domain.Endpoint)) *domain.Endpoint {
	for {
		check(s.running, endpoint)
		if checked := s.present(endpoint); checked == nil || !checked.LastChecked.IsZero() {
			return checked
		}
		// The scheduler was quicker, or its URL was being checked for the endpoint before it.
		select {
		case <-s.running.Done():
			return nil
		case <-time.After(firstCheckPause):
		}
	}
}

// Stop gracefully shuts down discovery components
func (s *DiscoveryService) Stop(ctx context.Context) error {
	s.logger.Info(" Stopping discovery service")

	defer func() {
		s.logger.ResetLine()
		s.logger.InfoWithStatus("Stopping discovery service", "OK")
	}()
	s.saveModels(ctx)
	if s.remembered != nil {
		s.remembered.Close()
	}
	if s.healthChecker != nil {
		if err := s.healthChecker.StopChecking(ctx); err != nil {
			s.logger.Warn("  Failed to stop health checker", "error", err)
		}
	}

	if s.modelDiscovery != nil {
		if err := s.modelDiscovery.Stop(ctx); err != nil {
			s.logger.Warn("  Failed to stop model discovery", "error", err)
		}
	}
	return nil
}

// Dependencies returns service dependencies
func (s *DiscoveryService) Dependencies() []string {
	return []string{"stats"}
}

// GetRegistry returns the model registry
func (s *DiscoveryService) GetRegistry() (domain.ModelRegistry, error) {
	if s.registry == nil {
		return nil, errors.New("model registry not initialised")
	}
	return s.registry, nil
}

// GetEndpointRepository returns the endpoint repository
func (s *DiscoveryService) GetEndpointRepository() (domain.EndpointRepository, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialised")
	}
	return s.endpointRepo, nil
}

// GetHealthChecker returns the health checker
func (s *DiscoveryService) GetHealthChecker() (*health.HTTPHealthChecker, error) {
	if s.healthChecker == nil {
		return nil, errors.New("health checker not initialised")
	}
	return s.healthChecker, nil
}

// GetDiscoveryService returns itself as a ports.DiscoveryService
func (s *DiscoveryService) GetDiscoveryService() (ports.DiscoveryService, error) {
	if s.registry == nil || s.endpointRepo == nil {
		return nil, errors.New("discovery service not fully initialised")
	}
	return s, nil
}

// GetHealthyEndpoints implements ports.DiscoveryService
func (s *DiscoveryService) GetHealthyEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialized")
	}
	endpoints, err := s.endpointRepo.GetHealthy(ctx)
	if err != nil || !domain.IsViaOlla(ctx) {
		return endpoints, err
	}
	return domain.WithoutPeers(endpoints), nil
}

// GetEndpoints implements ports.DiscoveryService
func (s *DiscoveryService) GetEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	if s.endpointRepo == nil {
		return nil, errors.New("endpoint repository not initialized")
	}
	return s.endpointRepo.GetAll(ctx)
}

// RefreshEndpoints implements ports.DiscoveryService
func (s *DiscoveryService) RefreshEndpoints(ctx context.Context) error {
	// For static discovery, endpoints don't change, so this is a no-op
	// In a dynamic discovery implementation, this would refresh from the discovery source
	return nil
}

// SetStatsService sets the stats service dependency
func (s *DiscoveryService) SetStatsService(statsService *StatsService) {
	s.statsService = statsService
}

// SetPurgeDeadEndpointsFn registers a function to call with the endpoints that are not
// dead whenever a backend has died. Used by the proxy layer
// to evict sticky session entries for dead backends without waiting for TTL expiry.
func (s *DiscoveryService) SetPurgeDeadEndpointsFn(fn func([]*domain.Endpoint)) {
	s.purgeDeadFn.Store(&fn)
}

// SetAskSoonFn registers a function to call with each endpoint that has just come up.
func (s *DiscoveryService) SetAskSoonFn(fn func(*domain.Endpoint)) { s.askSoonFn.Store(&fn) }

func (s *DiscoveryService) askSoon(endpoint *domain.Endpoint) {
	if fn := s.askSoonFn.Load(); fn != nil {
		(*fn)(endpoint)
	}
}

// SetOwnNames says which names mean something here, whatever peers call theirs.
func (s *DiscoveryService) SetOwnNames(ctx context.Context, useOf discovery.NameUseFn) {
	if s.modelDiscovery != nil {
		s.modelDiscovery.SetOwnNames(ctx, useOf)
	}
}

// UpdateEndpointStatus updates the status of an endpoint in the repository
func (s *DiscoveryService) UpdateEndpointStatus(ctx context.Context, endpoint *domain.Endpoint) error {
	if s.endpointRepo == nil {
		return errors.New("endpoint repository not initialized")
	}
	return s.endpointRepo.UpdateEndpoint(ctx, endpoint)
}

// newDiscoveryHTTPClient builds the client model discovery uses. Discovery sends
// the endpoint's auth and custom headers, so it must not route through an
// environment proxy or follow a redirect to another host; both come from the
// shared backend constructor. Timeout is the configured per-request budget.
func newDiscoveryHTTPClient(timeout time.Duration) *http.Client {
	return factory.NewBackendHTTPClient(factory.BackendClientOptions{
		Timeout:             timeout,
		MaxIdleConns:        discovery.DefaultMaxIdleConnections,
		MaxIdleConnsPerHost: discovery.DefaultMaxIdleConnectionsPerHost,
		IdleConnTimeout:     discovery.DefaultIdleConnTimeout,
		TLSHandshakeTimeout: 10 * time.Second,
	})
}
