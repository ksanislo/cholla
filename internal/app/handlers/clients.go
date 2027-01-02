package handlers

import (
	"context"
	"errors"
	"fmt"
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
)

// RequireClientKey puts every route in mux behind a client's key, and passes the client
// on in the request context. Whose keys are valid is up to SetMembers, which has to come
// first. mux is open while that has no clients.
//
// Open to all are the health check, and the dashboard's own files behind its own access
// policy. The status API the dashboard reads takes a key or that same policy, and the page at
// the root only the policy. A viewer key opens all of these, and nothing else.
//
// The pages of the machines are for whoever may open the dashboard, see machinePages.
func (a *Application) RequireClientKey(mux *http.ServeMux) http.Handler {
	var wrongKeyNoted atomic.Bool

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// From here on it is only in the context, and there only if the client may name hosts.
		named := r.Header.Values(constants.HeaderXOllaHost)
		r.Header.Del(constants.HeaderXOllaHost)
		// Read once, so that everything about the request goes by the same set.
		members := a.members.Load()
		if members == nil {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		r = r.WithContext(withMembers(a.withNaming(r.Context()), members))
		clients := members.Clients
		// The pattern rather than the path, so a path the mux would clean or redirect
		// cannot pass for a different route.
		_, pattern := mux.Handler(r)
		if clients == nil {
			if !a.serveMachinePage(w, r, pattern) {
				mux.ServeHTTP(w, r)
			}
			return
		}
		// Before anything else, so that this header never comes with more rights than its
		// own, whatever other key or address the request has.
		if keys := r.Header.Values(constants.HeaderXOllaViewerKey); len(keys) > 0 {
			a.serveViewer(w, r, mux, pattern, clients.IsViewer(keys))
			return
		}
		// Before the client's key, which the page of a machine may send for that machine.
		if a.serveMachinePage(w, r, pattern) {
			return
		}
		switch pattern {
		case constants.DefaultHealthCheckEndpoint, rootHealthPath, dashboard.DashboardRoute, dashboard.SlashlessDashboardRoute:
			mux.ServeHTTP(w, r)
			return
		}

		client := clients.Authenticate(r.Header)
		if client == nil && isClientRoute(pattern) && pattern != domain.FleetPath {
			client = a.clientByNetwork(clients, r, &wrongKeyNoted)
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
		// Olla polling this one or taking a request back would use up its users' allowance.
		if isClientRoute(pattern) && !isRead(r) && pattern != domain.FleetPath {
			if wait, ok := client.Allow(); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(wait))
				a.rejectClient(w, r, pattern, client.Client.Name, http.StatusTooManyRequests, clientLimitReached)
				return
			}
		}
		r = r.WithContext(domain.WithClient(r.Context(), client.Client))
		if r = a.forNamedHosts(w, r, pattern, client.Client, named); r == nil {
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// clientByNetwork returns the client whose network the request comes from, or nil. noted is set
// once the log has one with a wrong key.
func (a *Application) clientByNetwork(clients *security.ClientRegistry, r *http.Request, noted *atomic.Bool) *security.AuthenticatedClient {
	client, wrongKey := clients.FromNetwork(r)
	if client != nil && wrongKey && noted.CompareAndSwap(false, true) {
		a.logger.Info("A request with an unknown key is let in for its network, others will not be logged",
			"client", client.Client.Name, "remote_addr", r.RemoteAddr)
	}
	return client
}

// forNamedHosts confines a request to the hosts that it names, if client may do that. It returns
// nil once it has refused the request.
func (a *Application) forNamedHosts(w http.ResponseWriter, r *http.Request, pattern string, client *domain.Client, named []string) *http.Request {
	if len(named) == 0 || !client.Hosts.Named {
		return r
	}
	names, status, err := a.namedHosts(r.Context(), named)
	if err != nil {
		if status == http.StatusNotFound && domain.IsViaOlla(r.Context()) {
			w.Header().Set(constants.HeaderXOllaUnserved, constants.UnservedNoHost)
		}
		a.rejectClient(w, r, pattern, client.Name, status, err.Error())
		return nil
	}
	return r.WithContext(domain.WithNamedHosts(r.Context(), names))
}

// errNoNamedHost is the same for a host that does not exist and one that is not in the
// client's keychain, so that names cannot be tried out.
var errNoNamedHost = errors.New("this API key may use none of the endpoints that the request is for")

// namedHosts reads which hosts a request is for. At least one has to be there for the client in
// ctx, or it is refused with status: it must not go to any other instead.
func (a *Application) namedHosts(ctx context.Context, values []string) (names []string, status int, err error) {
	if names, err = domain.ParseNamedHosts(values); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("%s: %w", constants.HeaderXOllaHost, err)
	}
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for a request that names its endpoints", "error", err)
		return nil, http.StatusServiceUnavailable, errors.New("the endpoints are not known at the moment")
	}
	if len(domain.AllowedEndpoints(domain.WithNamedHosts(ctx, names), endpoints)) == 0 {
		return nil, http.StatusNotFound, errNoNamedHost
	}
	return names, 0, nil
}

// isClientRoute reports whether pattern is about models, rather than about this Olla.
func isClientRoute(pattern string) bool {
	return strings.HasPrefix(pattern, constants.DefaultOllaProxyPathPrefix) || strings.HasPrefix(pattern, rootAPIPrefix)
}

// viewerRoutes are the dashboard, the data it shows, and how much room there is.
var viewerRoutes = map[string]struct{}{
	dashboard.RootRoute:               {},
	dashboard.DashboardRoute:          {},
	dashboard.SlashlessDashboardRoute: {},
	"/internal/status":                {},
	"/internal/status/endpoints":      {},
	"/internal/status/models":         {},
	"/internal/stats/queue":           {},
	"/internal/stats/requests":        {},
	historyPath:                       {},
	"/internal/stats/sticky":          {},
	"/internal/stats/translators":     {},
	"/internal/process":               {},
	placesPath:                        {},
}

// serveViewer answers a request that carries a viewer key: reading the dashboard, the pages of
// the machines on it, and nothing else.
func (a *Application) serveViewer(w http.ResponseWriter, r *http.Request, mux http.Handler, pattern string, valid bool) {
	if !valid {
		a.rejectClient(w, r, pattern, "", http.StatusUnauthorized, viewerKeyInvalid)
		return
	}
	r = r.WithContext(dashboard.WithViewer(r.Context()))
	if a.serveMachinePage(w, r, pattern) {
		return
	}
	// With an Origin it is another site's script, using the visitor's login, and an image or a
	// link there says so in another way. The page's own files are no secret, and some browsers
	// send an Origin for them.
	page := pattern == dashboard.RootRoute || pattern == dashboard.DashboardRoute || pattern == dashboard.SlashlessDashboardRoute
	data := !page || r.URL.Path == dashboard.SettingsPath
	if _, ok := viewerRoutes[pattern]; !ok || !isRead(r) || data && (r.Header.Get("Origin") != "" || util.FromOtherSite(r.Header)) {
		a.rejectClient(w, r, pattern, "", http.StatusForbidden, viewerPathRefused)
		return
	}
	mux.ServeHTTP(w, r)
}

func isRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// isDashboardRead reports whether a request without a key may read the status API, or the
// page at the root, because it comes from where the dashboard is allowed to be opened.
func (a *Application) isDashboardRead(r *http.Request, pattern string) bool {
	if !strings.HasPrefix(pattern, "/internal/") && pattern != "/version" && pattern != dashboard.RootRoute {
		return false
	}
	// A link on another site may lead to the page, but to none of its data.
	return dashboard.PermitsRead(a.Config.Dashboard, r) && (pattern == dashboard.RootRoute || !util.FromOtherSite(r.Header))
}

// noteRejected logs a refused request, but not each of many from one address.
func (a *Application) noteRejected(r *http.Request, client string, status int, reason string) {
	rl := a.Config.Server.RateLimits
	clientIP := util.GetClientIP(r, rl.TrustProxyHeaders, rl.TrustedProxyCIDRsParsed)
	if !a.rejectLog.allowClient(clientIP, status) {
		return
	}
	fields := []any{"client_ip", clientIP, "method", r.Method, "path", r.URL.Path, "status", status, "reason", reason}
	if client != "" {
		fields = append(fields, "client", client)
	}
	a.logger.Warn("Client rejected", fields...)
}

// rejectClient answers in the error format of the API the request was for.
func (a *Application) rejectClient(w http.ResponseWriter, r *http.Request, pattern, client string, status int, message string) {
	a.noteRejected(r, client, status, message)

	// Refused before any host saw it, so a calling Olla may try elsewhere.
	security.MarkUnserved(w, r)
	route := a.routeRegistry.GetRoutes()[pattern]
	if client != "" && (route.IsProxy || route.IsTranslator) {
		security.DrainForOlla(w, r)
	}

	if reject := route.Reject; reject != nil {
		reject(w, r, status, message)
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
	if profile.NamedHosts != nil {
		ctx = domain.WithNamedHosts(ctx, profile.NamedHosts)
	}
	if profile.InspectionMeta != nil {
		if named, ok := profile.InspectionMeta.Load(inspectionMetaNamingKey); ok {
			ctx = context.WithValue(ctx, namingContextKey{}, named)
		}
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
	return a.endpointURLs(ctx, domain.AllowedEndpoints)
}

// listedEndpointURLs is visibleEndpointURLs for what a request is told of the models and
// endpoints here. One that came through an Olla hears nothing of the peers, which it cannot
// reach.
func (a *Application) listedEndpointURLs(ctx context.Context) (map[string]struct{}, error) {
	if domain.ClientFrom(ctx) == nil && !domain.IsViaOlla(ctx) {
		return nil, nil //nolint:nilnil // nil means everything is visible
	}
	return a.endpointURLs(ctx, usableEndpoints)
}

func (a *Application) endpointURLs(ctx context.Context, choose func(context.Context, []*domain.Endpoint) []*domain.Endpoint) (map[string]struct{}, error) {
	endpoints, err := a.repository.GetAll(ctx)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]struct{}, len(endpoints))
	for _, endpoint := range choose(ctx, endpoints) {
		visible[endpoint.URLString] = struct{}{}
	}
	return visible, nil
}

// visibleModels leaves out models, and copies of models, on endpoints the request may not
// use. Names that only such an endpoint uses go too.
func (a *Application) visibleModels(ctx context.Context, models []*domain.UnifiedModel) ([]*domain.UnifiedModel, error) {
	visible, err := a.listedEndpointURLs(ctx)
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
	visible, err := a.listedEndpointURLs(ctx)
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
