package handlers

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/util"
)

const (
	clientKeyRequired  = "a valid Olla API key is required"
	clientLimitReached = "this API key has reached its request limit"
	viewerKeyInvalid   = "the dashboard viewer key is not valid"
	viewerPathRefused  = "the dashboard viewer key only allows reading the dashboard"

	// maxDrainedBody bounds what is read of a refused request without a body limit.
	maxDrainedBody = 32 << 20
)

// RequireClientKey puts every route in mux behind a client's key, and passes the client
// on in the request context. A nil registry leaves mux open, as without clients.
//
// Open to all are the health check, and the dashboard's own files behind its own access
// policy. The status API the dashboard reads takes a key or that same policy. A viewer key
// opens both, and only those.
func (a *Application) RequireClientKey(mux *http.ServeMux, clients *security.ClientRegistry) http.Handler {
	if clients == nil {
		return mux
	}
	a.logger.Info("Client keys required", "clients", clients.Len(), "dashboard_reads_status_without_key", a.Config.Dashboard.Enabled)

	networks := clients.Networks()
	if len(networks) > 0 {
		a.logger.Warn("Requests from these networks need NO KEY. Do not run a proxy, tunnel or port forward on them that lets others reach this port",
			"networks", networks)
	}
	var wrongKeyNoted atomic.Bool

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The pattern rather than the path, so a path the mux would clean or redirect
		// cannot pass for a different route.
		_, pattern := mux.Handler(r)
		// Before anything else, so that this header never comes with more rights than its
		// own, whatever other key or address the request has.
		if keys := r.Header.Values(constants.HeaderXOllaViewerKey); len(keys) > 0 {
			a.serveViewer(w, r, mux, pattern, clients.IsViewer(keys))
			return
		}
		switch pattern {
		case constants.DefaultHealthCheckEndpoint, rootHealthPath, dashboard.DashboardRoute, dashboard.SlashlessDashboardRoute:
			mux.ServeHTTP(w, r)
			return
		}

		client := clients.Authenticate(r.Header)
		if client == nil && isClientRoute(pattern) && pattern != domain.FleetPath {
			var wrongKey bool
			client, wrongKey = clients.FromNetwork(r)
			if client != nil && wrongKey && wrongKeyNoted.CompareAndSwap(false, true) {
				a.logger.Info("A request with an unknown key is let in for its network, others will not be logged",
					"client", client.Client.Name, "remote_addr", r.RemoteAddr)
			}
		}
		if client == nil {
			if a.isDashboardRead(r, pattern) {
				mux.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			a.rejectClient(w, r, pattern, "", http.StatusUnauthorized, clientKeyRequired)
			return
		}

		// The same URL answers differently per key, which a cache only assumes for
		// Authorization.
		w.Header().Add("Vary", "Authorization, X-Api-Key")

		// Only inference counts: listing models and polling status are cheap, and another
		// Olla polling this one would use up its users' allowance.
		if isClientRoute(pattern) && !isRead(r) {
			if wait, ok := client.Allow(); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(wait))
				a.rejectClient(w, r, pattern, client.Client.Name, http.StatusTooManyRequests, clientLimitReached)
				return
			}
		}
		mux.ServeHTTP(w, r.WithContext(domain.WithClient(r.Context(), client.Client)))
	})
}

// isClientRoute reports whether pattern is about models, rather than about this Olla.
func isClientRoute(pattern string) bool {
	return strings.HasPrefix(pattern, constants.DefaultOllaProxyPathPrefix) || strings.HasPrefix(pattern, rootAPIPrefix)
}

// viewerRoutes are the dashboard, the data it shows, and how much room there is.
var viewerRoutes = map[string]struct{}{
	dashboard.DashboardRoute:          {},
	dashboard.SlashlessDashboardRoute: {},
	"/internal/status":                {},
	"/internal/status/endpoints":      {},
	"/internal/status/models":         {},
	"/internal/stats/queue":           {},
	"/internal/stats/requests":        {},
	"/internal/stats/sticky":          {},
	"/internal/stats/translators":     {},
	"/internal/process":               {},
	placesPath:                        {},
}

// serveViewer answers a request that carries a viewer key: reading the dashboard, and
// nothing else.
func (a *Application) serveViewer(w http.ResponseWriter, r *http.Request, mux http.Handler, pattern string, valid bool) {
	if !valid {
		a.rejectClient(w, r, pattern, "", http.StatusUnauthorized, viewerKeyInvalid)
		return
	}
	// With an Origin it is another site's script, using the visitor's login. The page's own
	// files are no secret, and some browsers send one for them.
	data := pattern != dashboard.DashboardRoute || r.URL.Path == dashboard.SettingsPath
	if _, ok := viewerRoutes[pattern]; !ok || !isRead(r) || data && r.Header.Get("Origin") != "" {
		a.rejectClient(w, r, pattern, "", http.StatusForbidden, viewerPathRefused)
		return
	}
	mux.ServeHTTP(w, r.WithContext(dashboard.WithViewer(r.Context())))
}

func isRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// isDashboardRead reports whether a request without a key may read the status API because
// it comes from where the dashboard is allowed to be opened.
//
// A request that went through a proxy never qualifies: behind one, everybody appears to
// come from the proxy's own address, which is usually an allowed one.
// Neither does one with an Origin, which a browser sends for another site's script.
func (a *Application) isDashboardRead(r *http.Request, pattern string) bool {
	if !a.Config.Dashboard.Enabled || !isRead(r) || util.ClientKey(r.Header) != "" {
		return false
	}
	if !strings.HasPrefix(pattern, "/internal/") && pattern != "/version" {
		return false
	}
	if dashboard.ViaProxy(r.Header) || r.Header.Get("Origin") != "" {
		return false
	}
	return dashboard.Permits(a.Config.Dashboard, r)
}

// rejectClient answers in the error format of the API the request was for.
func (a *Application) rejectClient(w http.ResponseWriter, r *http.Request, pattern, client string, status int, message string) {
	rl := a.Config.Server.RateLimits
	clientIP := util.GetClientIP(r, rl.TrustProxyHeaders, rl.TrustedProxyCIDRsParsed)
	if a.rejectLog.allowClient(clientIP, status) {
		fields := []any{"client_ip", clientIP, "method", r.Method, "path", r.URL.Path, "status", status, "reason", message}
		if client != "" {
			fields = append(fields, "client", client)
		}
		a.logger.Warn("Client rejected", fields...)
	}

	// Refused before any host saw it, so a calling Olla may try elsewhere. It has to be
	// able to read that: answering a large body that is still arriving can end in a reset.
	markUnserved(w, r)
	if client != "" && r.Body != nil && domain.IsViaOlla(r.Context()) {
		limit := a.Config.Server.RequestLimits.MaxBodySize
		if limit <= 0 {
			limit = maxDrainedBody
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, limit))
	}

	if reject := a.routeRegistry.GetRoutes()[pattern].Reject; reject != nil {
		reject(w, status, message)
		return
	}
	w.Header().Set(constants.HeaderXOllaRequestID, util.GenerateRequestID())
	writeAPIError(w, nativePath(r.URL.Path), status, "", message)
}

// profileContext carries who a request came from to lookups made after its own context is
// out of reach, without tying them to the request being cancelled.
func profileContext(profile *domain.RequestProfile) context.Context {
	ctx := context.Background()
	if profile == nil {
		return ctx
	}
	if profile.ViaOlla {
		ctx = domain.WithViaOlla(ctx)
	}
	if profile.Client != nil {
		ctx = domain.WithClient(ctx, profile.Client)
	}
	return ctx
}

// usableEndpoints leaves out the endpoints that this request must not reach: hosts its
// client has no key for, and peers when it came from one.
func usableEndpoints(ctx context.Context, endpoints []*domain.Endpoint) []*domain.Endpoint {
	if domain.IsViaOlla(ctx) {
		endpoints = domain.WithoutPeers(endpoints)
	}
	return domain.AllowedEndpoints(ctx, endpoints)
}

// routeModel asks the routing strategy for the endpoints to use. For a client, a model it
// may not use is one that does not exist: "exists but unavailable" would reveal it.
func (a *Application) routeModel(ctx context.Context, model string, candidates []*domain.Endpoint) ([]*domain.Endpoint, *domain.ModelRoutingDecision, error) {
	if domain.ClientFrom(ctx) != nil {
		visible, err := a.visibleEndpointURLs(ctx)
		if err != nil {
			a.logger.Error("Failed to read the endpoints a client may use", "error", err)
			visible = map[string]struct{}{}
		}
		ctx = domain.WithVisibleEndpoints(ctx, visible)
	}
	return a.modelRegistry.GetRoutableEndpointsForModel(ctx, model, candidates)
}

// visibleEndpointURLs is the set of endpoints the client may use, or nil when client
// keys are not configured.
func (a *Application) visibleEndpointURLs(ctx context.Context) (map[string]struct{}, error) {
	if domain.ClientFrom(ctx) == nil {
		return nil, nil //nolint:nilnil // nil means everything is visible
	}
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]struct{}, len(endpoints))
	for _, endpoint := range domain.AllowedEndpoints(ctx, endpoints) {
		visible[endpoint.URLString] = struct{}{}
	}
	return visible, nil
}

// visibleModels leaves out models, and copies of models, on endpoints the client may not
// use. Names that only such an endpoint uses go too.
func (a *Application) visibleModels(ctx context.Context, models []*domain.UnifiedModel) ([]*domain.UnifiedModel, error) {
	visible, err := a.visibleEndpointURLs(ctx)
	if err != nil || visible == nil {
		return models, err
	}
	out := make([]*domain.UnifiedModel, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		var sources []domain.SourceEndpoint
		hidden, kept := map[string]bool{}, map[string]bool{}
		for _, source := range model.SourceEndpoints {
			if _, ok := visible[source.EndpointURL]; ok {
				sources = append(sources, source)
				kept[source.NativeName] = true
			} else {
				hidden[source.NativeName] = true
			}
		}
		if len(sources) == 0 {
			continue
		}
		// The registry shares its models, so narrow a copy.
		narrowed := *model
		narrowed.SourceEndpoints = sources
		narrowed.Aliases = make([]domain.AliasEntry, 0, len(model.Aliases))
		for _, alias := range model.Aliases {
			if kept[alias.Name] || !hidden[alias.Name] {
				narrowed.Aliases = append(narrowed.Aliases, alias)
			}
		}
		out = append(out, &narrowed)
	}
	return out, nil
}

func (a *Application) visibleUnifiedModels(ctx context.Context, registry unifiedModelsGetter) ([]*domain.UnifiedModel, error) {
	models, err := registry.GetUnifiedModels(ctx)
	if err != nil {
		return nil, err
	}
	return a.visibleModels(ctx, models)
}

// visibleModelMap is visibleModels for the registry's per-endpoint view.
func (a *Application) visibleModelMap(ctx context.Context) (map[string]*domain.EndpointModels, error) {
	models, err := a.modelRegistry.GetEndpointModelMap(ctx)
	if err != nil {
		return nil, err
	}
	visible, err := a.visibleEndpointURLs(ctx)
	if err != nil || visible == nil {
		return models, err
	}
	out := make(map[string]*domain.EndpointModels, len(visible))
	for url, list := range models {
		if _, ok := visible[url]; ok {
			out[url] = list
		}
	}
	return out, nil
}

// visibleModelStats leaves out endpoints the client may not use, and models no other
// endpoint has. The counts that remain cover every client.
func (a *Application) visibleModelStats(ctx context.Context) (map[string]ports.ModelStats, map[string]map[string]ports.EndpointModelStats) {
	models, byEndpoint := a.statsCollector.GetModelStats(), a.statsCollector.GetModelEndpointStats()
	client := domain.ClientFrom(ctx)
	if client == nil {
		return models, byEndpoint
	}

	visible := make(map[string]ports.ModelStats)
	show := func(model string) {
		if stats, ok := models[model]; ok {
			visible[model] = stats
		}
	}
	// The breakdown is often off, so what the endpoints list now has to decide as well.
	if catalogue, err := a.visibleModelMap(ctx); err == nil {
		for _, endpoint := range catalogue {
			for _, model := range endpoint.Models {
				show(model.Name)
			}
		}
	}
	visibleByEndpoint := make(map[string]map[string]ports.EndpointModelStats)
	for model, endpoints := range byEndpoint {
		for key, stats := range endpoints {
			if _, ok := client.Keychain[stats.EndpointName]; !ok {
				continue
			}
			if visibleByEndpoint[model] == nil {
				visibleByEndpoint[model] = make(map[string]ports.EndpointModelStats)
			}
			visibleByEndpoint[model][key] = stats
			show(model)
		}
	}
	return visible, visibleByEndpoint
}
