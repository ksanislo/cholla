package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/metrics"
	"github.com/thushan/olla/internal/adapter/proxy"
	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

const (
	// defaultConnectionKeepAlive is the fallback when the proxy config omits
	// connection_keep_alive. Matches the app-layer default to keep behaviour
	// identical for operators who haven't set the field.
	defaultConnectionKeepAlive = 5 * time.Second
)

// ProxyServiceWrapper adapts the core proxy implementation to the service lifecycle
// model. It manages the creation of load balancers and proxy engines, ensuring they
// receive validated endpoints from the discovery service.
type ProxyServiceWrapper struct {
	proxyService ports.ProxyService
	loadBalancer domain.EndpointSelector
	// innerBalancer is loadBalancer without the sticky session wrapper.
	innerBalancer    domain.EndpointSelector
	endpointRepo     domain.EndpointRepository
	discoveryService ports.DiscoveryService
	statsCollector   ports.StatsCollector
	metricsExtractor ports.MetricsExtractor
	logger           logger.StyledLogger
	config           *config.ProxyConfig
	// stickyWrapper is non-nil when sticky sessions are enabled; held separately
	// so Stop() can shut down its background goroutine.
	stickyWrapper *balancer.StickySessionWrapper
	// admission is non-nil when requests may have to wait or clients have limits.
	admission *balancer.Admission
	// loadedModelsPoller is non-nil when an endpoint reports its loaded models.
	loadedModelsPoller *discovery.LoadedModelsPoller
	requestLog         *stats.RequestLog
	statsService       *StatsService
	discoverySvc       *DiscoveryService
	securityService    *SecurityService
	modelRanks         map[string]int
	loadedModels       *balancer.LoadedModels // nil when loaded models play no part
	taskModels         [][]string
	downgradeAfter     time.Duration
	recentNeed         time.Duration
	// limitsClients is whether a client has a max_concurrent.
	limitsClients atomic.Bool
}

// NewProxyServiceWrapper creates a new proxy service wrapper
func NewProxyServiceWrapper(
	config *config.ProxyConfig,
	logger logger.StyledLogger,
) *ProxyServiceWrapper {
	return &ProxyServiceWrapper{
		config:     config,
		logger:     logger,
		requestLog: stats.NewRequestLog(),
	}
}

// RequestLog returns the record of what requests took.
func (s *ProxyServiceWrapper) RequestLog() *stats.RequestLog {
	return s.requestLog
}

// Name returns the service name
func (s *ProxyServiceWrapper) Name() string {
	return "proxy"
}

// Start initialises the proxy service and load balancer
func (s *ProxyServiceWrapper) Start(ctx context.Context) error {
	s.logger.Info("Initialising proxy service")

	// Get dependencies from services
	if s.statsService != nil {
		collector, err := s.statsService.GetCollector()
		if err != nil {
			return fmt.Errorf("failed to get stats collector: %w", err)
		}
		s.statsCollector = collector
	}
	if s.discoverySvc != nil {
		repo, err := s.discoverySvc.GetEndpointRepository()
		if err != nil {
			return fmt.Errorf("failed to get endpoint repository: %w", err)
		}
		s.endpointRepo = repo

		discService, err := s.discoverySvc.GetDiscoveryService()
		if err != nil {
			return fmt.Errorf("failed to get discovery service: %w", err)
		}
		s.discoveryService = discService
	}

	// Create load balancer
	priorityOptions := []balancer.PriorityOption{
		balancer.WithPriorityBusyThreshold(s.config.PriorityBusyThreshold), balancer.WithLogger(s.logger),
		balancer.WithReservedSlots(s.config.RankRouting.LowMax), // only matters where an endpoint has some
	}
	loadedModels, err := s.newLoadedModels(ctx)
	if err != nil {
		return err
	}
	if loadedModels != nil {
		priorityOptions = append(priorityOptions, balancer.WithLoadedModels(loadedModels))
	}
	if s.config.Queue.Enabled {
		priorityOptions = append(priorityOptions, balancer.WithQueue())
	}
	// What each host took says who would give an urgent request its first token soonest.
	priorityOptions = append(priorityOptions, balancer.WithSoonest(s.requestLog))
	balancerFactory := balancer.NewFactory(s.statsCollector, priorityOptions...)
	s.loadBalancer, err = balancerFactory.Create(s.config.LoadBalancer)
	if err != nil {
		return fmt.Errorf("failed to create load balancer: %w", err)
	}
	s.innerBalancer = s.loadBalancer
	s.logger.Info("Load balancer created", "type", s.config.LoadBalancer)
	if s.config.RankRouting.Enabled && s.config.LoadBalancer != balancer.DefaultBalancerPriority {
		s.logger.Warn("rank_routing is only used by the priority load balancer, ranks will not affect routing",
			"load_balancer", s.config.LoadBalancer)
	}

	s.applyStickySessions()
	s.applyAdmission()

	// Create proxy configuration
	proxyConfig := s.createProxyConfiguration()

	// Create a discovery service adapter
	s.discoveryService = &endpointRepositoryAdapter{repo: s.endpointRepo}

	metricsExtractor := s.newMetricsExtractor()
	s.metricsExtractor = metricsExtractor

	// Create proxy service
	proxyFactory := proxy.NewFactory(s.statsCollector, metricsExtractor, s.logger)
	s.proxyService, err = proxyFactory.Create(s.config.Engine, s.discoveryService, s.loadBalancer, proxyConfig)
	if err != nil {
		return fmt.Errorf("failed to create proxy service: %w", err)
	}

	// Last, so a failed start leaves no goroutine behind.
	if s.endpointRepo != nil {
		var sink discovery.LoadedModelsSink
		if loadedModels != nil { // a nil pointer in the interface would not be nil
			sink = loadedModels
		}
		s.loadedModelsPoller = discovery.NewLoadedModelsPoller(s.endpointRepo, sink, s.logger)
		if s.statsCollector != nil {
			s.loadedModelsPoller.CountOwnRequests(s.statsCollector.GetConnectionCount)
		}
		s.loadedModelsPoller.ReportRequests(s.requestLog)
		if s.discoverySvc != nil {
			s.discoverySvc.SetAskSoonFn(s.loadedModelsPoller.AskSoon) // before the first round, which has those that are up already
		}
		s.loadedModelsPoller.Start()
	}

	s.logger.Info("Proxy service initialised",
		"engine", s.config.Engine,
		"profile", s.config.Profile,
		"balancer", s.config.LoadBalancer)

	return nil
}

// newLoadedModels returns the loaded-model tracker for the priority balancer. It is there even
// if no endpoint reports its models, since one that does may be added at any time.
func (s *ProxyServiceWrapper) newLoadedModels(ctx context.Context) (*balancer.LoadedModels, error) {
	if s.endpointRepo == nil {
		return nil, nil //nolint:nilnil // nil means the feature is off
	}
	endpoints, err := s.endpointRepo.GetAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list endpoints: %w", err)
	}
	reporting := 0
	for _, endpoint := range endpoints {
		if endpoint.ReportsLoaded() {
			reporting++
		}
	}
	if s.config.LoadBalancer != balancer.DefaultBalancerPriority {
		if reporting > 0 {
			s.logger.Warn("Only the priority load balancer avoids model swaps, loaded_models_url will not affect its choice",
				"load_balancer", s.config.LoadBalancer)
		}
		return nil, nil //nolint:nilnil // nil means the feature is off
	}
	if reporting > 0 {
		s.logger.Info("Avoiding model swaps on endpoints that report loaded models",
			"endpoints", reporting,
			"hot_overflow", s.config.ModelAffinity.HotOverflow,
			"swap_protect", s.config.ModelAffinity.SwapProtect)
	}
	models := balancer.NewLoadedModels(s.config.ModelAffinity.HotOverflow, s.config.ModelAffinity.SwapProtect,
		s.config.ModelAffinity.AlongsideModels...)
	models.LoadEmptyAt(s.config.ModelAffinity.LoadEmptyAtPercent)
	models.SetTasks(s.taskModels)
	models.SetRanking(s.modelRanks, s.downgradeAfter, s.recentNeed)
	s.loadedModels = models
	return models, nil
}

// SetModelRanking says which tier each model is in, when a better one may make room for a worse
// one, and how far back a host looks for what requests needed. The first call has to come before
// Start.
func (s *ProxyServiceWrapper) SetModelRanking(ranking *config.ModelRanking, downgradeAfter, recentNeed time.Duration) {
	ranks, tasks := ranking.Ranks(), ranking.TaskModels()
	if s.loadedModels != nil {
		s.loadedModels.SetTasks(tasks)
		s.loadedModels.SetRanking(ranks, downgradeAfter, recentNeed)
		return
	}
	s.modelRanks, s.taskModels, s.downgradeAfter, s.recentNeed = ranks, tasks, downgradeAfter, recentNeed
}

// SeeksChat reports whether another list of chats may tell where the request's conversation is.
func (s *ProxyServiceWrapper) SeeksChat(ctx context.Context, endpoints []*domain.Endpoint) bool {
	return s.stickyWrapper != nil && s.stickyWrapper.SeeksChat(ctx, endpoints)
}

// PinnedModel returns the model that a request's conversation has had so far, if known.
func (s *ProxyServiceWrapper) PinnedModel(ctx context.Context) string {
	if s.stickyWrapper == nil {
		return ""
	}
	return s.stickyWrapper.PinnedModel(ctx)
}

// ModelsOn returns what an endpoint has loaded, or nil if that is not known.
func (s *ProxyServiceWrapper) ModelsOn(endpoint *domain.Endpoint) []balancer.ModelStatus {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		return priority.ModelsOn(endpoint)
	}
	return nil
}

// GoBack returns an endpoint that is to load the model it goes back to in place of a better one.
func (s *ProxyServiceWrapper) GoBack(ctx context.Context, endpoints []*domain.Endpoint, asked ...*domain.Endpoint) balancer.GoingBack {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		return priority.GoBack(ctx, endpoints, asked...)
	}
	return balancer.GoingBack{}
}

// IsNeeded reports whether something has asked for the endpoint's better model meanwhile.
func (s *ProxyServiceWrapper) IsNeeded(endpoint *domain.Endpoint) bool {
	priority, ok := s.innerBalancer.(*balancer.PrioritySelector)
	return ok && priority.IsNeeded(endpoint)
}

// NamedToLoad returns a free endpoint and the model that somebody has asked for by its name.
func (s *ProxyServiceWrapper) NamedToLoad(endpoints []*domain.Endpoint) (endpoint *domain.Endpoint, model string) {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		return priority.NamedToLoad(endpoints)
	}
	return nil, ""
}

// NamedFailed notes that the endpoint did not load it.
func (s *ProxyServiceWrapper) NamedFailed(endpoint *domain.Endpoint, model string) {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		priority.NamedFailed(endpoint, model)
	}
}

// IsComing reports whether the endpoint has the model or is about to load it.
func (s *ProxyServiceWrapper) IsComing(endpoint *domain.Endpoint, model string) bool {
	priority, ok := s.innerBalancer.(*balancer.PrioritySelector)
	return ok && priority.IsComing(endpoint, model)
}

// ForgetLoad says that nobody has the endpoint load the model any more.
func (s *ProxyServiceWrapper) ForgetLoad(endpoint *domain.Endpoint, model string) {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		priority.ForgetLoad(endpoint, model)
	}
}

// GoBackFailed notes that the endpoint could not.
func (s *ProxyServiceWrapper) GoBackFailed(endpoint *domain.Endpoint) {
	if priority, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		priority.GoBackFailed(endpoint)
	}
}

// newMetricsExtractor builds the metrics extractor, returning nil when the profile
// factory or extractor cannot be created: the proxy runs fine without provider metrics.
func (s *ProxyServiceWrapper) newMetricsExtractor() ports.MetricsExtractor {
	s.logger.Info("Creating metrics extractor...")
	profileFactory, err := profile.NewFactoryWithDefaults()
	if err != nil {
		s.logger.Warn("Failed to create profile factory for metrics extraction", "error", err)
		// Continue without metrics extraction
		profileFactory = nil
	} else {
		s.logger.Info("Profile factory created successfully",
			"profiles", profileFactory.GetAvailableProfiles())
	}

	var metricsExtractor ports.MetricsExtractor
	if profileFactory != nil {
		metricsExtractor, err = metrics.NewExtractor(profileFactory, s.logger)
		if err != nil {
			s.logger.Warn("Failed to create metrics extractor", "error", err)
			// Continue without metrics extraction
			metricsExtractor = nil
		} else {
			s.logger.Info("Metrics extractor initialized successfully")
			// Pre-validate profiles for metrics extraction
			for _, profileName := range profileFactory.GetAvailableProfiles() {
				if inferenceProfile, profileErr := profileFactory.GetProfile(profileName); profileErr == nil {
					if extractor, ok := metricsExtractor.(*metrics.Extractor); ok {
						if validationErr := extractor.ValidateProfile(inferenceProfile); validationErr != nil {
							s.logger.Debug("Profile metrics validation failed",
								"profile", profileName, "error", validationErr)
						}
					}
				}
			}
		}
	}
	return metricsExtractor
}

// cleanupable is an optional interface implemented by proxy engines that own
// background goroutines or connection pools that must be released on shutdown.
// Using a type-assert rather than embedding in ports.ProxyService keeps the
// interface minimal and avoids forcing all current and future implementations
// to add a no-op method.
type cleanupable interface {
	Cleanup()
}

// Stop gracefully shuts down the proxy service
func (s *ProxyServiceWrapper) Stop(ctx context.Context) error {
	s.logger.Info(" Stopping proxy service")

	if s.loadedModelsPoller != nil {
		s.loadedModelsPoller.Stop()
	}
	if s.stickyWrapper != nil {
		s.stickyWrapper.Stop()
	}

	// Call Cleanup on the proxy engine if it supports it. This stops the
	// cleanupLoop goroutine and releases per-endpoint connection pools,
	// preventing a goroutine/resource leak if the engine is ever rebuilt
	// in-process.
	if c, ok := s.proxyService.(cleanupable); ok {
		c.Cleanup()
	}

	defer func() {
		s.logger.ResetLine()
		s.logger.InfoWithStatus("Stopping proxy service", "OK")
	}()
	return nil
}

// Dependencies returns service dependencies
func (s *ProxyServiceWrapper) Dependencies() []string {
	return []string{"discovery", "security", "stats"}
}

// createProxyConfiguration builds engine-specific configuration. The proxy factory
// will augment this with engine-specific settings (e.g., connection pool parameters
// for Olla engine).
func (s *ProxyServiceWrapper) createProxyConfiguration() *proxy.Configuration {
	keepAlive := s.config.ConnectionKeepAlive
	if keepAlive == 0 {
		keepAlive = defaultConnectionKeepAlive
	}
	return &proxy.Configuration{
		ProxyPrefix:           "",
		ConnectionTimeout:     s.config.ConnectionTimeout,
		ConnectionKeepAlive:   keepAlive,
		ResponseTimeout:       s.config.ResponseTimeout,
		ReadTimeout:           s.config.ReadTimeout,
		ResponseHeaderTimeout: s.config.ResponseHeaderTimeout,
		TLSHandshakeTimeout:   s.config.TLSHandshakeTimeout,
		StreamBufferSize:      s.config.StreamBufferSize,
		Retry: proxyconfig.RetryPolicy{
			Disabled:        !s.config.Retry.Enabled,
			MaxAttempts:     s.config.Retry.MaxAttempts,
			NoNonIdempotent: !s.config.Retry.NonIdempotent,
			UnavailableWait: s.config.Retry.UnavailableWait,

			ContextBytesPerToken: s.contextBytesPerToken(),
		},
	}
}

func (s *ProxyServiceWrapper) contextBytesPerToken() float64 {
	if !s.config.ContextFit.Enabled {
		return 0
	}
	return s.config.ContextFit.BytesPerToken
}

// GetProxyService returns the underlying proxy service
func (s *ProxyServiceWrapper) GetProxyService() (ports.ProxyService, error) {
	if s.proxyService == nil {
		return nil, errors.New("proxy service not initialised")
	}
	return s.proxyService, nil
}

// GetLoadBalancer returns the load balancer
func (s *ProxyServiceWrapper) GetLoadBalancer() (domain.EndpointSelector, error) {
	if s.loadBalancer == nil {
		return nil, errors.New("load balancer not initialised")
	}
	return s.loadBalancer, nil
}

// StickyStats returns a point-in-time snapshot of sticky session metrics,
// or nil when sticky sessions are disabled or not yet initialised.
func (s *ProxyServiceWrapper) StickyStats() *balancer.StickyStats {
	if s.stickyWrapper == nil {
		return nil
	}
	stats := s.stickyWrapper.Stats()
	return &stats
}

// Fleet reports what requests for offers would meet on endpoints. Balancers that do not
// weigh loaded models report capacity alone.
func (s *ProxyServiceWrapper) Fleet(ctx context.Context, endpoints []*domain.Endpoint, offers []balancer.FleetOffer) domain.FleetReport {
	selector, ok := s.innerBalancer.(*balancer.PrioritySelector)
	if !ok {
		selector = balancer.NewPrioritySelector(s.statsCollector)
	}
	return selector.Fleet(ctx, endpoints, offers)
}

// OccupancyChange returns a channel that is closed when the next request begins or ends, or
// nil if the balancer does not notice.
func (s *ProxyServiceWrapper) OccupancyChange() <-chan struct{} {
	if selector, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		return selector.OccupancyChange()
	}
	return nil
}

// GiveBack ends the wait of a request that another Olla handed over to wait here, and returns
// false if none of client's with that id waits.
func (s *ProxyServiceWrapper) GiveBack(client *domain.Client, id string) bool {
	return s.admission != nil && s.admission.GiveBack(client, id)
}

// PeerFree returns how many places a peer has for this Olla, if that is known.
func (s *ProxyServiceWrapper) PeerFree(endpoint *domain.Endpoint) (free int, ok bool) {
	selector, isPriority := s.innerBalancer.(*balancer.PrioritySelector)
	if !isPriority {
		return 0, false
	}
	return selector.PeerFree(endpoint)
}

// RoomFor returns what is known of the places for model on endpoint.
func (s *ProxyServiceWrapper) RoomFor(endpoint *domain.Endpoint, model string) domain.ModelRoom {
	if selector, ok := s.innerBalancer.(*balancer.PrioritySelector); ok {
		return selector.RoomFor(endpoint, model)
	}
	return domain.ModelRoom{}
}

// PurgeDeadEndpoints removes sticky session entries that point to backends absent
// from alive. It is a no-op when sticky sessions are disabled.
func (s *ProxyServiceWrapper) PurgeDeadEndpoints(alive []*domain.Endpoint) {
	if s.stickyWrapper != nil {
		s.stickyWrapper.PurgeDeadEndpoints(alive)
	}
}

// endpointRepositoryAdapter provides interface adaptation between the domain repository
// and the discovery service interface expected by the proxy layer.
type endpointRepositoryAdapter struct {
	repo domain.EndpointRepository
}

func (a *endpointRepositoryAdapter) GetEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	return a.repo.GetAll(ctx)
}

func (a *endpointRepositoryAdapter) GetHealthyEndpoints(ctx context.Context) ([]*domain.Endpoint, error) {
	endpoints, err := a.repo.GetHealthy(ctx)
	if err != nil || !domain.IsViaOlla(ctx) {
		return endpoints, err
	}
	return domain.WithoutPeers(endpoints), nil
}

func (a *endpointRepositoryAdapter) RefreshEndpoints(ctx context.Context) error {
	// No-op for static endpoints
	return nil
}

func (a *endpointRepositoryAdapter) UpdateEndpointStatus(ctx context.Context, endpoint *domain.Endpoint) error {
	// Update endpoint status in repository
	return a.repo.UpdateEndpoint(ctx, endpoint)
}

// SetStatsService sets the stats service dependency
func (s *ProxyServiceWrapper) SetStatsService(statsService *StatsService) {
	s.statsService = statsService
}

// SetDiscoveryService sets the discovery service dependency
func (s *ProxyServiceWrapper) SetDiscoveryService(discoveryService *DiscoveryService) {
	s.discoverySvc = discoveryService
}

// SetSecurityService sets the security service dependency
func (s *ProxyServiceWrapper) SetSecurityService(securityService *SecurityService) {
	s.securityService = securityService
}

// SetLimitsClients says whether a client has a max_concurrent.
func (s *ProxyServiceWrapper) SetLimitsClients(limits bool) { s.limitsClients.Store(limits) }

// MembersChanged adapts the routing to a change of clients and endpoints that has been
// committed. endpoints are those there are now.
func (s *ProxyServiceWrapper) MembersChanged(change *discovery.EndpointChange, endpoints []*domain.Endpoint) {
	if s.stickyWrapper != nil && len(change.Removed) > 0 {
		s.stickyWrapper.PurgeDeadEndpoints(slices.DeleteFunc(slices.Clone(endpoints), func(e *domain.Endpoint) bool { return e.Availability.Gone() }))
	}
	if engine, ok := s.proxyService.(interface{ ForgetEndpoint(name string) }); ok {
		for _, endpoint := range change.Removed {
			engine.ForgetEndpoint(endpoint.Name)
		}
	}
	if collector, ok := s.statsCollector.(interface{ SetEndpointName(url, name string) }); ok {
		for _, endpoint := range change.Added {
			collector.SetEndpointName(endpoint.URLString, endpoint.Name)
		}
	}
	if s.loadedModelsPoller != nil {
		s.loadedModelsPoller.MembersChanged()
	}
	if s.admission != nil {
		s.admission.MembersChanged()
	}
}

// applyAdmission puts the queue and the clients' limits in front of the load balancer. It
// counts even without either, so that a limit that a client gets later is right at once.
func (s *ProxyServiceWrapper) applyAdmission() {
	priority, _ := s.innerBalancer.(*balancer.PrioritySelector)
	s.admission = balancer.NewAdmission(s.loadBalancer, priority, s.stickyWrapper, s.config.Queue, s.liveEndpoints, s.logger)
	s.loadBalancer = s.admission
	if s.config.Queue.Enabled {
		s.logger.Info("Requests wait for a free place", "max_wait", s.config.Queue.MaxWait,
			"max_queued", s.config.Queue.MaxQueued, "max_queued_per_client", s.config.Queue.MaxQueuedPerClient)
	}
}

// liveEndpoints lists what takes requests right now.
func (s *ProxyServiceWrapper) liveEndpoints() []*domain.Endpoint {
	endpoints, err := s.endpointRepo.GetHealthy(context.Background())
	if err != nil {
		s.logger.Error("Failed to list endpoints for waiting requests", "error", err)
	}
	return endpoints
}

// CloseQueue refuses the requests that wait, for a shutdown.
func (s *ProxyServiceWrapper) CloseQueue() {
	if s.admission != nil {
		s.admission.Close()
	}
}

// AdmissionStats reports what is running and waiting: for client alone, or everybody when
// nil. ok is false when nothing depends on it.
func (s *ProxyServiceWrapper) AdmissionStats(ctx context.Context, client *domain.Client) (stats domain.AdmissionStats, ok bool) {
	if s.admission == nil || !s.config.Queue.Enabled && !s.limitsClients.Load() {
		return stats, false
	}
	endpoints, err := s.endpointRepo.GetAll(ctx)
	if err != nil {
		s.logger.Error("Failed to list endpoints for the queue statistics", "error", err)
	}
	return s.admission.Stats(client, endpoints), true
}

// Shares returns what the client in ctx may use of each of endpoints, by name, or nil when
// places are not counted.
func (s *ProxyServiceWrapper) Shares(ctx context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
	if s.admission == nil || !s.config.Queue.Enabled && !s.limitsClients.Load() {
		return nil
	}
	return s.admission.Shares(ctx, endpoints)
}

// applyStickySessions wraps the current load balancer with KV-cache affinity routing
// when sticky sessions are enabled. It also wires the purge function into the discovery
// service immediately after the wrapper is assigned, ensuring the write of stickyWrapper
// happens-before the health-checker goroutine can observe it via PurgeDeadEndpoints.
func (s *ProxyServiceWrapper) applyStickySessions() {
	if !s.config.StickySessions.Enabled {
		return
	}
	if unknown := balancer.UnknownKeySources(s.config.StickySessions); len(unknown) > 0 {
		s.logger.Warn("Ignoring unknown sticky session key sources", "sources", unknown)
	}
	sw := balancer.NewStickySessionWrapper(s.loadBalancer, s.config.StickySessions)
	sw.Start()
	s.stickyWrapper = sw
	s.loadBalancer = sw
	s.logger.Info("Sticky session affinity enabled",
		"idle_ttl_seconds", s.config.StickySessions.IdleTTLSeconds,
		"max_sessions", s.config.StickySessions.MaxSessions,
		"key_sources", s.config.StickySessions.KeySources)

	// stickyWrapper is now initialised — register the purge hook so that sticky
	// session entries for dead backends are evicted on health-check failure rather
	// than waiting for the session TTL to expire.
	if s.discoverySvc != nil {
		s.discoverySvc.SetPurgeDeadEndpointsFn(s.PurgeDeadEndpoints)
	}
}
