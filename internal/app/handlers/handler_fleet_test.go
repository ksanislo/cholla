package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/version"
)

type fleetRegistry struct {
	mockSimpleModelRegistry
	models map[string][]string // by endpoint URL
}

func (r *fleetRegistry) GetModelsForEndpoint(_ context.Context, endpointURL string) ([]*domain.ModelInfo, error) {
	var infos []*domain.ModelInfo
	for _, name := range r.models[endpointURL] {
		infos = append(infos, &domain.ModelInfo{Name: name})
	}
	return infos, nil
}

func (r *fleetRegistry) GetEndpointsForModel(_ context.Context, model string) ([]string, error) {
	var urls []string
	for endpointURL, models := range r.models {
		if slices.Contains(models, model) {
			urls = append(urls, endpointURL)
		}
	}
	return urls, nil
}

func TestFleetHandler(t *testing.T) {
	host := func(name string, peer bool) *domain.Endpoint {
		return &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, MaxActive: 2, Peer: peer}
	}
	log := &mockStyledLogger{}
	cfg := config.DefaultConfig()
	cfg.ModelAliases = map[string][]string{"default": {"Small", "Big"}, "elsewhere": {"Theirs"}, "Big": {"Big", "big-mlx"}}
	app := &Application{
		Config:         cfg,
		logger:         log,
		statsCollector: &mockStatsCollector{},
		aliasResolver:  registry.NewAliasResolverWithUnification(cfg.ModelAliases, log, false),
		quality:        newQualityRanking(&config.ModelRanking{Tiers: []config.QualityTier{{Name: "top", Models: []string{"Big"}}, {Name: "any", Models: []string{"Small"}}}}, config.QualityConfig{}),
		modelRegistry: &fleetRegistry{models: map[string][]string{
			"http://a": {"Big", "Small"}, "http://b": {"Small"}, "http://peer": {"Small", "Theirs"},
		}},
	}

	get := func(ctx context.Context, endpoints ...*domain.Endpoint) (int, domain.FleetReport, map[string]domain.FleetModel) {
		app.discoveryService = &mockDiscoveryServiceWithHealthy{endpoints: endpoints}
		w := httptest.NewRecorder()
		app.fleetHandler(w, httptest.NewRequest(http.MethodGet, domain.FleetPath, http.NoBody).WithContext(ctx))
		assert.NotContains(t, w.Body.String(), "http://", "addresses must stay private")
		var report domain.FleetReport
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
		models := map[string]domain.FleetModel{}
		for _, m := range report.Models {
			models[m.ID] = m
		}
		return w.Code, report, models
	}
	a, b, peer := host("a", false), host("b", false), host("peer", true)

	status, report, models := get(t.Context(), a, b, peer)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, 4, report.Free)
	assert.Equal(t, version.Version, report.Cholla)
	assert.Len(t, models, 5, "models, alias and tiers of own hosts only: %v", models)
	assert.Equal(t, 4, models["Small"].Free)
	assert.Equal(t, 2, models["Big"].Free)
	assert.Equal(t, 4, models["default"].Free)
	assert.Equal(t, domain.FleetKindAlias, models["default"].Kind)
	assert.Equal(t, domain.FleetKindModel, models["Big"].Kind, "an alias that lists itself is still that model")
	assert.Equal(t, 2, models["min:top"].Free)
	assert.Equal(t, 4, models["min:any"].Free)

	onlyB := domain.WithClient(t.Context(), &domain.Client{Keychain: map[string]domain.ClientCredential{"b": {}, "peer": {}}})
	status, report, models = get(onlyB, a, b, peer)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, 2, report.Free)
	assert.NotContains(t, models, "Big", "the client has no key for a")

	status, report, _ = get(t.Context(), peer)
	assert.Equal(t, http.StatusServiceUnavailable, status, "a peer's hosts are not ours to offer")
	assert.False(t, report.Available)
	assert.NotNil(t, report.Models)
}

func TestMarkUnserved(t *testing.T) {
	for _, via := range []bool{false, true} {
		r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		if via {
			r = r.WithContext(domain.WithViaOlla(r.Context()))
		}
		w := httptest.NewRecorder()
		security.MarkUnserved(w, r)
		assert.Equal(t, via, w.Header().Get(constants.HeaderXOllaUnserved) != "")
	}
}

func TestFleetReport_SameRevisionInAnyOrder(t *testing.T) {
	hosts := []*domain.Endpoint{
		{Name: "a", URLString: "http://a", Status: domain.StatusHealthy, MaxActive: 2},
		{Name: "b", URLString: "http://b", Status: domain.StatusHealthy, MaxActive: 1},
	}
	log := &mockStyledLogger{}
	aliases := map[string][]string{"Default": {"Model-A"}, "default": {"model-a"}}
	discovery := &mockDiscoveryServiceWithHealthy{}
	app := &Application{
		Config: config.DefaultConfig(), logger: log, statsCollector: &mockStatsCollector{}, discoveryService: discovery,
		aliasResolver: registry.NewAliasResolverWithUnification(aliases, log, false),
		modelRegistry: &fleetRegistry{models: map[string][]string{"http://a": {"Model-A"}, "http://b": {"model-a"}}},
	}
	seen := map[string]bool{}
	for range 40 {
		slices.Reverse(hosts)
		discovery.endpoints = slices.Clone(hosts)
		seen[app.fleetReport(t.Context()).Revision] = true
	}
	assert.Len(t, seen, 1, "nothing has changed")
}
