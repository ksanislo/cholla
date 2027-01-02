package discovery

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util"
	"github.com/thushan/olla/pkg/envresolver"
)

const (
	MinHealthCheckInterval = 1 * time.Second
	MaxHealthCheckTimeout  = 30 * time.Second

	// Defaults applied when the user omits timing fields in their endpoint config.
	// Without these, a zero value would fail the minimum-interval validator on startup.
	DefaultCheckInterval = 5 * time.Second
	DefaultCheckTimeout  = 2 * time.Second
	// DefaultOfflineAfter lets a busy host miss a check or two. One that refuses connections is
	// offline at once all the same.
	DefaultOfflineAfter = 3
	DefaultPriority     = 100
)

type StaticEndpointRepository struct {
	endpoints      map[string]*domain.Endpoint
	profileFactory *profile.Factory
	logger         logger.StyledLogger
	mu             sync.RWMutex
}

// SetLogger lets LoadFromConfig report config problems (duplicate URLs). Optional: a nil
// logger keeps the repository silent, as in tests and tools that load endpoints directly.
func (r *StaticEndpointRepository) SetLogger(l logger.StyledLogger) {
	r.logger = l
}

func NewStaticEndpointRepository() *StaticEndpointRepository {
	profileFactory, err := profile.NewFactoryWithDefaults()
	if err != nil {
		// For tests, use empty profile dir to get built-in profiles
		profileFactory, _ = profile.NewFactory("")
	}
	return &StaticEndpointRepository{
		endpoints:      make(map[string]*domain.Endpoint),
		profileFactory: profileFactory,
	}
}

func NewStaticEndpointRepositoryWithFactory(factory *profile.Factory) *StaticEndpointRepository {
	return &StaticEndpointRepository{
		endpoints:      make(map[string]*domain.Endpoint),
		profileFactory: factory,
	}
}

// GetAll, GetHealthy and GetRoutable return only what the client in ctx may use. Every
// route, retry and status page gets its endpoints here, so none of them can forget to.
// GetHealthy and GetRoutable leave out paused endpoints for the same reason, unless ctx
// asks for them.
func (r *StaticEndpointRepository) GetAll(ctx context.Context) ([]*domain.Endpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(r.endpoints) == 0 {
		return []*domain.Endpoint{}, nil
	}

	endpoints := make([]*domain.Endpoint, 0, len(r.endpoints))
	for _, endpoint := range r.endpoints {
		if !domain.MayUse(ctx, endpoint) {
			continue
		}
		endpointCopy := *endpoint
		endpoints = append(endpoints, &endpointCopy)
	}
	return endpoints, nil
}

func (r *StaticEndpointRepository) GetHealthy(ctx context.Context) ([]*domain.Endpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Pre-allocate with capacity of all endpoints (worst case)
	unavailable := domain.IncludesUnavailable(ctx)
	healthy := make([]*domain.Endpoint, 0, len(r.endpoints))
	for _, endpoint := range r.endpoints {
		if (unavailable || endpoint.Status == domain.StatusHealthy) && domain.MayUse(ctx, endpoint) && endpoint.Availability.UsableFor(ctx) {
			healthyCopy := *endpoint
			healthy = append(healthy, &healthyCopy)
		}
	}

	return healthy, nil
}

func (r *StaticEndpointRepository) GetRoutable(ctx context.Context) ([]*domain.Endpoint, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Pre-allocate with capacity of all endpoints (worst case)
	routable := make([]*domain.Endpoint, 0, len(r.endpoints))
	for _, endpoint := range r.endpoints {
		if endpoint.Status.IsRoutable() && domain.MayUse(ctx, endpoint) && endpoint.Availability.UsableFor(ctx) {
			routableCopy := *endpoint
			routable = append(routable, &routableCopy)
		}
	}

	return routable, nil
}

func (r *StaticEndpointRepository) UpdateEndpoint(ctx context.Context, endpoint *domain.Endpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := endpoint.URL.String()
	existing, exists := r.endpoints[key]
	if !exists || endpoint.Availability.Removed() {
		// With the same URL there may be a new one, which this says nothing about.
		return &domain.EndpointNotFoundError{URL: key}
	}
	if endpoint.LastChecked.Before(existing.LastChecked) {
		// A check of a dead host may take seconds. Meanwhile a request can find out that the
		// host is gone, and the check, which knows only that it missed, would put it back.
		return domain.ErrOutdatedCheck
	}

	existing.Status = endpoint.Status
	existing.Availability.SetOut(!endpoint.Status.IsRoutable())
	existing.LastChecked = endpoint.LastChecked
	existing.ConsecutiveFailures = endpoint.ConsecutiveFailures
	existing.BackoffMultiplier = endpoint.BackoffMultiplier
	existing.NextCheckTime = endpoint.NextCheckTime
	existing.LastLatency = endpoint.LastLatency
	existing.RateLimitedUntil = endpoint.RateLimitedUntil

	return nil
}

func (r *StaticEndpointRepository) Exists(ctx context.Context, endpointURL *url.URL) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	key := endpointURL.String()
	_, exists := r.endpoints[key]
	return exists
}

func (r *StaticEndpointRepository) warnHoldPaths(cfg config.EndpointConfig) {
	if r.logger == nil {
		return
	}
	for _, warning := range holdPathWarnings(cfg.HoldFiles) {
		r.logger.Warn("Hold file cannot work", "endpoint", cfg.Name, "reason", warning)
	}
}

// LoadFromConfig replaces all endpoints and what is known about them. Prepare changes them
// while they are in use.
func (r *StaticEndpointRepository) LoadFromConfig(ctx context.Context, configs []config.EndpointConfig) error {
	endpoints, err := r.build(configs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.endpoints = endpoints
	r.mu.Unlock()
	return nil
}

// build checks configs and makes endpoints of them, by URL.
func (r *StaticEndpointRepository) build(configs []config.EndpointConfig) (map[string]*domain.Endpoint, error) {
	now := time.Now()
	newEndpoints := make(map[string]*domain.Endpoint, len(configs))
	firstNameByURL := make(map[string]string, len(configs))

	for _, cfg := range configs {
		if err := r.completeEndpointConfig(&cfg); err != nil {
			return nil, err
		}

		var resolved resolvedAuth
		if cfg.Auth != nil {
			if err := validateAuth(cfg.Name, cfg.Auth); err != nil {
				return nil, err
			}
			var rerr error
			resolved, rerr = resolveAuth(cfg.Name, cfg.Auth)
			if rerr != nil {
				return nil, rerr
			}
		}

		endpointURL, err := url.Parse(cfg.URL)
		if err != nil {
			return nil, fmt.Errorf("endpoint %q: url could not be parsed", cfg.Name)
		}

		urlString := endpointURL.String()

		// Resolve URL defaults using fallback hierarchy: explicit config → profile defaults → universal defaults
		healthCheckPath, modelPath := r.resolveURLDefaults(cfg)

		// Build health check and model URLs using ResolveURLPath to preserve
		// the base URL's path prefix. This handles both relative paths and absolute URLs correctly,
		// preserving nested paths like http://localhost:12434/engines/llama.cpp/
		healthCheckURLString := util.ResolveURLPath(urlString, healthCheckPath)
		modelURLString := util.ResolveURLPath(urlString, modelPath)

		healthCheckURL, err := url.Parse(healthCheckURLString)
		if err != nil {
			return nil, fmt.Errorf("endpoint %q: health_check_url could not be parsed", cfg.Name)
		}

		modelURL, err := url.Parse(modelURLString)
		if err != nil {
			return nil, fmt.Errorf("endpoint %q: model_url could not be parsed", cfg.Name)
		}

		newEndpoint := &domain.Endpoint{
			Name:                  cfg.Name,
			URL:                   endpointURL,
			Type:                  cfg.Type,
			Priority:              *cfg.Priority,
			HealthCheckURL:        healthCheckURL,
			ModelUrl:              modelURL,
			ModelFilter:           cfg.ModelFilter,
			CheckInterval:         cfg.CheckInterval,
			CheckTimeout:          cfg.CheckTimeout,
			Status:                domain.StatusUnknown,
			URLString:             urlString,
			HealthCheckPathString: healthCheckPath,
			HealthCheckURLString:  healthCheckURLString,
			ModelURLString:        userModelURL(cfg, modelURLString),
			LoadedModelsURLString: resolveLoadedModelsURL(urlString, cfg.LoadedModelsURL),
			LoadedModelsFormat:    cfg.LoadedModelsFormat,
			SlotsURLString:        resolveLoadedModelsURL(urlString, cfg.SlotsURL),
			Availability:          domain.NewAvailability(holdFinder(cfg.HoldFiles), cfg.OnlyWhenLoaded, cfg.IdleUnload),
			OfflineAfter:          cfg.OfflineAfter,
			BackoffMultiplier:     1,
			NextCheckTime:         now,
			PreservePath:          cfg.PreservePath,
			MaxActive:             cfg.MaxActive,
			ReservedSlots:         cfg.ReservedSlots,
			JoinAtPercent:         cfg.JoinAtPercent,
			LoadClass:             loadClass(cfg),
			ReturnToPriority:      cfg.ReturnToPriority,
			MaxOtherVRAM:          int64(cfg.PauseWhenVRAMOtherGB * (1 << 30)),
			ContextSize:           cfg.ContextSize,
			ModelSlots:            cfg.ModelSlots,
			Peer:                  cfg.Peer,
			Pauses:                pauseSettings(&cfg),
		}

		if cfg.NoLoads {
			newEndpoint.Availability.WithoutLoads()
		}
		if cfg.Auth != nil {
			newEndpoint.AuthHeaderName, newEndpoint.AuthHeaderValue = precomputeAuthHeaders(resolved)
			newEndpoint.ForwardClientKey = cfg.Auth.ForwardClientKey
		}

		if len(cfg.Headers) > 0 {
			resolvedHeaders := make(map[string]string, len(cfg.Headers))
			for k, v := range cfg.Headers {
				expanded, herr := envresolver.ExpandStrict(v)
				if herr != nil {
					return nil, fmt.Errorf("endpoint %q: header %q: %w", cfg.Name, k, herr)
				}
				resolvedHeaders[k] = expanded
			}
			newEndpoint.Headers = resolvedHeaders
		}

		// Endpoints are keyed by URL, so a repeat silently replaces the earlier entry. Existing
		// configs must keep loading, so warn rather than reject.
		r.noteURL(firstNameByURL, urlString, cfg.Name)
		r.warnHoldPaths(cfg)
		newEndpoints[urlString] = newEndpoint
	}
	r.warnJoinsNobody(newEndpoints)
	r.warnJoinsUnseen(newEndpoints)

	return newEndpoints, nil
}

// loadClass is the class the endpoint names, or the normal one. The config has already said
// whether the word is one of the five.
func loadClass(cfg config.EndpointConfig) domain.LoadClass {
	class, _ := domain.ParseLoadClass(cfg.LoadClass)
	return class
}

// warnJoinsNobody warns about endpoints that wait for others to fill, when there are none for
// them to wait for.
func (r *StaticEndpointRepository) warnJoinsNobody(endpoints map[string]*domain.Endpoint) {
	if r.logger == nil {
		return
	}
	highest := math.MinInt
	for _, endpoint := range endpoints {
		highest = max(highest, endpoint.Priority)
	}
	for _, endpoint := range endpoints {
		switch {
		case endpoint.JoinAtPercent > 0 && endpoint.Priority == highest:
			r.logger.Warn("join_at_percent does nothing, because no endpoint has a higher priority", "endpoint", endpoint.Name)
		case waitsForEarlier(endpoint) && noOneToWaitFor(endpoint, endpoints):
			r.logger.Warn("the load_class does nothing, because there is no endpoint for it to wait for", "endpoint", endpoint.Name)
		}
	}
}

// warnJoinsUnseen warns about endpoints that do not say what they have loaded, where a join
// goes by that.
func (r *StaticEndpointRepository) warnJoinsUnseen(endpoints map[string]*domain.Endpoint) {
	if r.logger == nil {
		return
	}
	for _, name := range joinsUnseen(endpoints) {
		r.logger.Warn("the join neither adds nor counts this endpoint while others report their loaded models, because it does not: set loaded_models_url or slots_url",
			"endpoint", name)
	}
}

// joinsUnseen names the endpoints that take part in a join and report nothing: the ones that
// wait for others to fill, and the ones a waiter counts, for the marks need both to report.
func joinsUnseen(endpoints map[string]*domain.Endpoint) []string {
	var names []string
	for _, endpoint := range endpoints {
		if endpoint.ReportsLoaded() {
			continue
		}
		if waitsForOthers(endpoint) || countedBySomeone(endpoint, endpoints) {
			names = append(names, endpoint.Name)
		}
	}
	slices.Sort(names)
	return names
}

// waitsForOthers reports whether the endpoint opens its places one at a time, waiting for others
// to fill first, as a join_at_percent or a waiting class does.
func waitsForOthers(e *domain.Endpoint) bool {
	return e.JoinAtPercent > 0 || e.LoadClass.Waits()
}

// noOneToWaitFor reports whether no other endpoint is one the waiter counts, so its marks have
// nothing to count and the waiting never holds it back.
func noOneToWaitFor(endpoint *domain.Endpoint, all map[string]*domain.Endpoint) bool {
	for _, other := range all {
		if other != endpoint && countedBy(other, endpoint) {
			return false
		}
	}
	return true
}

// countedBySomeone reports whether some endpoint that waits counts v among the fills it watches.
func countedBySomeone(v *domain.Endpoint, all map[string]*domain.Endpoint) bool {
	for _, self := range all {
		if self != v && waitsForOthers(self) && countedBy(v, self) {
			return true
		}
	}
	return false
}

// standsBehind reports whether a stands behind b in the order the classes and the priorities
// give, the order the balancer ranks endpoints by.
func standsBehind(a, b *domain.Endpoint) bool {
	if rank := a.LoadClass.Rank() - b.LoadClass.Rank(); rank != 0 {
		return rank > 0
	}
	return a.Priority < b.Priority
}

// countedBy reports whether v is among the endpoints whose fill decides when self takes a new
// chat: those that stand before it, and for the front-loaded only the normal ones, which are
// what its marks are the mirror of. It follows the order the balancer uses.
func countedBy(v, self *domain.Endpoint) bool {
	if self.LoadClass == domain.ClassFrontLoaded {
		return v.LoadClass.Rank() == domain.ClassNormal.Rank()
	}
	return standsBehind(self, v)
}

// waitsForEarlier reports whether the class holds its chats back for the endpoints before it to
// fill first, as the rear-loaded and all-last ones do. The front-loaded one is not: it opens its
// first place at once and mirrors the normal endpoints, so it takes chats even when there are no
// normal ones, and so is never called out for having nothing to wait for.
func waitsForEarlier(e *domain.Endpoint) bool {
	return e.LoadClass == domain.ClassRearLoaded || e.LoadClass == domain.ClassAllLast
}

// noteURL records which endpoint first claimed a URL and warns when a later one repeats it.
func (r *StaticEndpointRepository) noteURL(firstNameByURL map[string]string, urlString, name string) {
	if first, dup := firstNameByURL[urlString]; dup && r.logger != nil {
		r.logger.Warn("Duplicate endpoint URL: the later endpoint replaces the earlier one",
			"url", urlString, "replaced", first, "replacedBy", name)
	}
	firstNameByURL[urlString] = name
}

// resolveLoadedModelsURL keeps an unset path empty: that is what marks an endpoint as not
// reporting its loaded models.
func resolveLoadedModelsURL(baseURL, path string) string {
	if path == "" {
		return ""
	}
	return util.ResolveURLPath(baseURL, path)
}

// userModelURL returns the resolved model URL only when discovery should treat it as a user
// choice. An auto-detected endpoint has no profile to supply a path yet, so the universal
// /v1/models default is a guess; leaving it empty lets each candidate probe its own path
// (Ollama's /api/tags, for one). An explicit model_url still overrides them (issue #86).
func userModelURL(cfg config.EndpointConfig, resolved string) string {
	if (cfg.Type == "" || cfg.Type == domain.ProfileAuto) && cfg.ModelURL == "" {
		return ""
	}
	return resolved
}

// resolveURLDefaults determines health check and model paths using fallback hierarchy:
// explicit config > profile defaults > universal defaults ("/", "/v1/models")
func (r *StaticEndpointRepository) resolveURLDefaults(cfg config.EndpointConfig) (healthCheckPath, modelPath string) {
	healthCheckPath = cfg.HealthCheckURL
	modelPath = cfg.ModelURL

	if healthCheckPath == "" || modelPath == "" {
		profileHealthPath, profileModelPath := r.applyProfileDefaults(cfg.Type, healthCheckPath, modelPath)
		if healthCheckPath == "" {
			healthCheckPath = profileHealthPath
		}
		if modelPath == "" {
			modelPath = profileModelPath
		}
	}

	return healthCheckPath, modelPath
}

// applyProfileDefaults retrieves defaults from profile configuration or returns universal fallbacks.
// Returns health check path (default "/") and model path (default "/v1/models").
func (r *StaticEndpointRepository) applyProfileDefaults(endpointType, healthCheckPath, modelPath string) (string, string) {
	// Try to get defaults from profile if a known type is specified (not empty or "auto")
	if endpointType != "" && endpointType != domain.ProfileAuto {
		profile, err := r.profileFactory.GetProfile(endpointType)
		if err == nil {
			if healthCheckPath == "" {
				healthCheckPath = profile.GetHealthCheckPath()
			}
			if modelPath == "" {
				if profileCfg := profile.GetConfig(); profileCfg != nil {
					modelPath = profileCfg.API.ModelDiscoveryPath
				}
			}
		}
	}

	// apply universal defaults for any remaining empty paths
	// (for "auto" type, unknown types, or if profile lookup failed)
	if healthCheckPath == "" {
		healthCheckPath = "/"
	}
	if modelPath == "" {
		modelPath = "/v1/models"
	}

	return healthCheckPath, modelPath
}

// applyEndpointDefaults fills in zero-value timing fields and an absent priority
// so that omitting them in YAML config is equivalent to specifying the defaults.
// Priority is a pointer so we can distinguish "omitted" (nil) from "explicitly 0",
// which is a valid lower-than-default value.
func applyEndpointDefaults(cfg *config.EndpointConfig) {
	if cfg.CheckInterval == 0 {
		cfg.CheckInterval = DefaultCheckInterval
	}
	if cfg.CheckTimeout == 0 {
		cfg.CheckTimeout = DefaultCheckTimeout
	}
	if cfg.OfflineAfter == 0 {
		cfg.OfflineAfter = DefaultOfflineAfter
	}
	if cfg.Priority == nil {
		p := DefaultPriority
		cfg.Priority = &p
	}
}

// completeEndpointConfig validates cfg and fills in what the operator left out.
func (r *StaticEndpointRepository) completeEndpointConfig(cfg *config.EndpointConfig) error {
	applyEndpointDefaults(cfg)
	applySaguaroDefaults(cfg)
	if err := r.validateEndpointConfig(*cfg); err != nil {
		return err
	}
	return applyPeerDefaults(cfg)
}

// validateEndpointConfig returns URL errors as-is (they already name the endpoint and
// field) and wraps the rest with the endpoint name.
func (r *StaticEndpointRepository) validateEndpointConfig(cfg config.EndpointConfig) error {
	if err := ValidateEndpointURLs(cfg); err != nil {
		return err
	}
	if err := r.validateEndpointSettings(cfg); err != nil {
		return fmt.Errorf("invalid endpoint config for %q: %w", cfg.Name, err)
	}
	return nil
}

func (r *StaticEndpointRepository) validateEndpointSettings(cfg config.EndpointConfig) error {
	// Allow empty health check and model URLs - they will get defaults from profile or fallback values
	// in LoadFromConfig. This enables simpler configuration when using known profile types.

	if cfg.CheckInterval < MinHealthCheckInterval {
		return fmt.Errorf("check_interval too short: minimum %v, got %v", MinHealthCheckInterval, cfg.CheckInterval)
	}

	if cfg.CheckTimeout >= cfg.CheckInterval {
		return fmt.Errorf("check_timeout (%v) must be less than check_interval (%v)", cfg.CheckTimeout, cfg.CheckInterval)
	}

	if cfg.CheckTimeout > MaxHealthCheckTimeout {
		return fmt.Errorf("check_timeout too long: maximum %v, got %v", MaxHealthCheckTimeout, cfg.CheckTimeout)
	}

	// Priority is guaranteed non-nil here: applyEndpointDefaults always runs before validation.
	if cfg.Priority != nil && *cfg.Priority < 0 {
		return fmt.Errorf("priority must be non-negative, got %d", *cfg.Priority)
	}

	if cfg.MaxActive < 0 {
		return fmt.Errorf("max_active must be non-negative, got %d", cfg.MaxActive)
	}

	if err := validateAvailability(&cfg); err != nil {
		return err
	}

	if cfg.Type != "" {
		if !r.profileFactory.ValidateProfileType(cfg.Type) {
			availableTypes := r.profileFactory.GetAvailableProfiles()
			availableTypes = append(availableTypes, domain.ProfileAuto)
			return fmt.Errorf("unsupported endpoint type: %s, supported types: %v", cfg.Type, availableTypes)
		}
	}

	return nil
}

// DuplicateEndpointURLWarnings describes each endpoint whose URL an earlier endpoint already
// uses, in the wording --validate-config shows. LoadFromConfig keys by URL, so these never
// register; reporting them ahead of time saves the operator a silent 404.
func DuplicateEndpointURLWarnings(configs []config.EndpointConfig) []string {
	var warnings []string
	firstNameByURL := make(map[string]string, len(configs))
	for _, cfg := range configs {
		// An invalid URL is a hard error elsewhere, and echoing it here could print a credential.
		if ValidateEndpointURLs(cfg) != nil {
			continue
		}
		u, err := url.Parse(cfg.URL)
		if err != nil {
			continue
		}
		key := u.String()
		if first, dup := firstNameByURL[key]; dup {
			warnings = append(warnings, fmt.Sprintf("endpoint %q reuses URL %s: it replaces %q, so only one is registered", cfg.Name, key, first))
			continue
		}
		firstNameByURL[key] = cfg.Name
	}
	return warnings
}
