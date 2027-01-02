package handlers

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/version"
)

// FleetFn reports what requests for offers would meet on endpoints.
type FleetFn func(ctx context.Context, endpoints []*domain.Endpoint, offers []balancer.FleetOffer) domain.FleetReport

// fleetHandler tells another Olla what this one's own hosts can do for the caller. With
// "after" it answers once that differs from the report of that revision, or after "wait". A
// POST with "recall" ends the wait of one of the caller's requests.
func (a *Application) fleetHandler(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get(domain.FleetRecall); r.Method == http.MethodPost && id != "" {
		givenBack := a.giveBackFn != nil && a.giveBackFn(domain.ClientFrom(r.Context()), id)
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(domain.FleetRecalled{GivenBack: &givenBack}); err != nil {
			a.logger.Debug("Failed to write whether a request was given back", "error", err)
		}
		return
	}
	report := a.awaitFleetReport(r)
	if report == nil {
		return // the caller has left
	}
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if !report.Available {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	if err := json.NewEncoder(w).Encode(report); err != nil {
		a.logger.Debug("Failed to write fleet report", "error", err)
	}
}

// fleetReport describes this Olla's own hosts. Peers are left out whoever asks: two Ollas
// would otherwise vouch for each other's hosts and keep reporting them after both sides had
// gone down.
func (a *Application) fleetReport(ctx context.Context) *domain.FleetReport {
	ctx = a.present(ctx) // the question may have been open for a while
	healthy, err := a.discoveryService.GetHealthyEndpoints(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for the fleet report", "error", err)
	}
	own := domain.AllowedEndpoints(ctx, domain.WithoutPeers(healthy))
	// They come in random order, and the first one decides how a name is spelt. A report that
	// reads differently each time would count as news.
	slices.SortFunc(own, func(x, y *domain.Endpoint) int { return strings.Compare(x.Name, y.Name) })

	ctx = a.withHighestRank(ctx)

	offers := a.fleetOffers(ctx, own)
	var report domain.FleetReport
	if a.fleetFn != nil {
		report = a.fleetFn(ctx, own, offers)
	} else {
		report = balancer.NewPrioritySelector(a.statsCollector).Fleet(ctx, own, offers)
	}
	report.Waits = a.Config.Proxy.Queue.Enabled
	report.Recalls = report.Waits && a.giveBackFn != nil
	report.Cholla = version.Version // nothing new to anyone who may ask: /version says it to the same keys
	limitReport(&report, domain.ClientFrom(ctx))
	report.Revision = revisionOf(&report)
	report.Changing = beingChanged() // no news to wait for, only to be found by who asks
	return &report
}

// limitReport takes out the room this Olla has: how many slots are free over all its hosts and
// on each name, and what a full host would still take. A client that sees only its own share
// keeps the names it may use and what it has of the hosts, and nothing of the rest. It is done
// before the revision, so that a change of the room is no news to it.
func limitReport(report *domain.FleetReport, client *domain.Client) {
	if client == nil || client.Hosts.Access != domain.HostsLimited {
		return
	}
	report.Free = 0
	for i := range report.Models {
		model := &report.Models[i]
		model.Slots, model.Free, model.Places, model.Overtake = domain.FleetSlots{}, 0, 0, nil
	}
}

// beingChanged reports whether the deploy tool is at work here. It says so with a file in the
// service's runtime folder, which systemd names.
func beingChanged() bool {
	folder := os.Getenv("RUNTIME_DIRECTORY")
	if folder == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(folder, "changing"))
	return err == nil
}

// withHighestRank has places kept for more important requests not count as free for a caller
// that cannot send any.
func (a *Application) withHighestRank(ctx context.Context) context.Context {
	if limit := rankCap(ctx); limit != nil && a.config(ctx).ReservesSlots() {
		return constants.WithRequestRank(ctx, domain.RequestRank{Rank: *limit})
	}
	return ctx
}

// longest is how long a request may be on one of endpoints.
func longest(endpoints []*domain.Endpoint, candidates map[string][]string) (said domain.PeerContext) {
	for _, endpoint := range endpoints {
		for _, model := range candidates[endpoint.URLString] {
			tokens := endpoint.ReliableContext(model)
			said.Tokens = max(said.Tokens, tokens)
			said.Open = said.Open || tokens == 0
		}
	}
	return said
}

// fleetOffers lists every name a request may use with the models behind it on endpoints.
// Aliases and quality classes are included so that an Olla without its own definition of
// one can still route it here.
func (a *Application) fleetOffers(ctx context.Context, endpoints []*domain.Endpoint) []balancer.FleetOffer {
	if a.modelRegistry == nil {
		return nil
	}
	offers := make(map[string]balancer.FleetOffer)
	// A host that is held or down for now still counts for what may be promised.
	known := endpoints
	if all, err := a.discoveryService.GetHealthyEndpoints(domain.WithUnavailableEndpoints(ctx)); err == nil {
		known = domain.AllowedEndpoints(ctx, domain.WithoutPeers(all))
	}
	named := a.naming(ctx)
	add := func(id, kind string, models []string, tokens int64) {
		key := strings.ToLower(id)
		if _, taken := offers[key]; taken {
			return
		}
		candidates := a.candidatesWithRoom(ctx, known, models, &contextRoom{tokens: tokens})
		if _, generated := named.generated[id]; generated && kind == domain.FleetKindAlias && (len(candidates) == 0 || !named.resolver.IsAlias(id)) {
			return // nobody has written it, so it is no news that it does not work
		}
		if kind == domain.FleetKindAlias && slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return slices.Contains(candidates[e.URLString], id) }) {
			// An alias that lists itself is the same model under several names. Peers that have
			// that model too would leave out a name that only stands for others.
			kind = domain.FleetKindModel
		}
		offers[key] = balancer.FleetOffer{ID: id, Kind: kind, Candidates: candidates, Context: longest(known, candidates)}
	}

	// In the order requests are resolved: an alias hides a model of the same name.
	if named.quality != nil {
		for rank, tier := range named.quality.tiers {
			add(config.QualityClassPrefix+tier.Name, domain.FleetKindQuality, named.quality.models(0, rank, nil), 0)
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(named.aliases)) {
		add(alias, domain.FleetKindAlias, named.aliases[alias], named.contextOf(alias))
	}
	for _, endpoint := range endpoints {
		models, err := a.modelRegistry.GetModelsForEndpoint(ctx, endpoint.URLString)
		if err != nil {
			a.logger.Debug("Failed to list models for the fleet report", "endpoint", endpoint.Name, "error", err)
			continue
		}
		for _, model := range models {
			add(model.Name, domain.FleetKindModel, []string{model.Name}, 0)
		}
	}
	// Sorted so that a reader comparing reports sees only real changes.
	return slices.SortedFunc(maps.Values(offers), func(x, y balancer.FleetOffer) int { return strings.Compare(x.ID, y.ID) })
}
