package handlers

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	fleetKindModel   = "model"
	fleetKindAlias   = "alias"
	fleetKindQuality = "quality"
)

// FleetFn reports what requests for offers would meet on endpoints.
type FleetFn func(ctx context.Context, endpoints []*domain.Endpoint, offers []balancer.FleetOffer) domain.FleetReport

// fleetHandler tells another Olla what this one's own hosts can do for the caller. Peers
// are left out whoever asks: two Ollas would otherwise vouch for each other's hosts and
// keep reporting them after both sides had gone down.
func (a *Application) fleetHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	healthy, err := a.discoveryService.GetHealthyEndpoints(ctx)
	if err != nil {
		a.logger.Error("Failed to list endpoints for the fleet report", "error", err)
	}
	client := domain.ClientFrom(ctx)
	own := slices.DeleteFunc(domain.WithoutPeers(healthy), func(e *domain.Endpoint) bool { return !client.Allows(e) })

	// Places kept for more important requests are not free for a caller that cannot send any.
	if limit := rankCap(ctx); limit != nil && a.Config.ReservesSlots() {
		ctx = constants.WithRequestRank(ctx, domain.RequestRank{Rank: *limit})
	}

	offers := a.fleetOffers(ctx, own)
	var report domain.FleetReport
	if a.fleetFn != nil {
		report = a.fleetFn(ctx, own, offers)
	} else {
		report = balancer.NewPrioritySelector(a.statsCollector).Fleet(ctx, own, offers)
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

// fleetOffers lists every name a request may use with the models behind it on endpoints.
// Aliases and quality classes are included so that an Olla without its own definition of
// one can still route it here.
func (a *Application) fleetOffers(ctx context.Context, endpoints []*domain.Endpoint) []balancer.FleetOffer {
	if a.modelRegistry == nil {
		return nil
	}
	offers := make(map[string]balancer.FleetOffer)
	add := func(id, kind string, models []string) {
		key := strings.ToLower(id)
		if _, taken := offers[key]; !taken {
			offers[key] = balancer.FleetOffer{ID: id, Kind: kind, Candidates: registry.ModelCandidates(ctx, models, a.modelRegistry, a.logger)}
		}
	}

	// In the order requests are resolved: an alias hides a model of the same name.
	if a.quality != nil {
		for rank, tier := range a.quality.tiers {
			add(config.QualityClassPrefix+tier.Name, fleetKindQuality, a.quality.models(0, rank, nil))
		}
	}
	if a.aliasResolver != nil {
		for alias, models := range a.Config.ModelAliases {
			add(alias, fleetKindAlias, models)
		}
	}
	for _, endpoint := range endpoints {
		models, err := a.modelRegistry.GetModelsForEndpoint(ctx, endpoint.URLString)
		if err != nil {
			a.logger.Debug("Failed to list models for the fleet report", "endpoint", endpoint.Name, "error", err)
			continue
		}
		for _, model := range models {
			add(model.Name, fleetKindModel, []string{model.Name})
		}
	}
	// Sorted so that a reader comparing reports sees only real changes.
	return slices.SortedFunc(maps.Values(offers), func(x, y balancer.FleetOffer) int { return strings.Compare(x.ID, y.ID) })
}

// markUnserved tells a calling Olla that no host here was given the request.
func markUnserved(w http.ResponseWriter, r *http.Request) {
	if domain.IsViaOlla(r.Context()) {
		w.Header().Set(constants.HeaderXOllaUnserved, "true")
	}
}
