package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

type extrasRegistry struct {
	mockSimpleModelRegistry
	models map[string]*domain.EndpointModels
}

func (r *extrasRegistry) GetEndpointModelMap(context.Context) (map[string]*domain.EndpointModels, error) {
	return r.models, nil
}

func TestModelsStatus_Extras(t *testing.T) {
	const big, small = "Qwen9-35B-A3B-UD-Q4_K_XL", "old-thing"
	host := func(name string, status domain.EndpointStatus, contextSize int64) *domain.Endpoint {
		return &domain.Endpoint{Name: name, URLString: "http://" + name, Status: status, ContextSize: contextSize, Availability: domain.NewAvailability(nil, false, 0)}
	}
	a, b, c, off := host("a", domain.StatusHealthy, 0), host("b", domain.StatusHealthy, 100000), host("c", domain.StatusHealthy, 0), host("off", domain.StatusOffline, 0)
	images := true
	a.Availability.SetInstalled([]domain.InstalledModel{
		{Name: big, Loaded: true, Context: 262144, Slots: 4, Images: &images, Size: 21_000_000_000, Quant: "Q4_K"},
		{Name: small, Context: 8192, Slots: 8, LoadTime: 12 * time.Second, Params: "8B"},
	})
	b.Availability.SetInstalled([]domain.InstalledModel{{Name: big, Quant: "Q8_0", Context: 131072, Slots: 2}, {Name: small}})
	b.Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "loading", Coming: big})

	seen := &domain.EndpointModels{Models: []*domain.ModelInfo{{Name: big, LastSeen: time.Now()}, {Name: small, LastSeen: time.Now()}}}
	ranking, err := config.ParseModelRanking([]byte("ranking: [" + big + ", " + small + ", gone]\ntasks: {coding: " + big + ", chat: {at_least: " + small + ", aliases: [x]}}"))
	require.NoError(t, err)
	log := &mockStyledLogger{}
	app := &Application{
		Config: config.DefaultConfig(), logger: log,
		repository:    &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return []*domain.Endpoint{a, b, c, off} }},
		modelRegistry: &extrasRegistry{models: map[string]*domain.EndpointModels{a.URLString: seen, b.URLString: seen, c.URLString: seen, off.URLString: seen}},
	}
	app.liveNaming.Store(newModelNaming(app.Config, ranking, log))
	app.rankingStatus.Store(&RankingStatus{MissingModels: []string{"gone"}})
	app.SetModelsOnFn(func(e *domain.Endpoint) []balancer.ModelStatus {
		if e == a {
			return []balancer.ModelStatus{{Model: big}}
		}
		return nil
	})
	get := func(client *domain.Client) (ModelStatusResponse, map[string]ModelSummary) {
		r := httptest.NewRequest(http.MethodGet, "/internal/status/models?detailed=true&group=family", nil)
		if client != nil {
			r = r.WithContext(domain.WithClient(r.Context(), client))
		}
		w := httptest.NewRecorder()
		app.modelsStatusHandler(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		var got ModelStatusResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		byName := map[string]ModelSummary{}
		for _, group := range got.ModelGroups {
			for _, model := range group.Models {
				byName[model.Name] = model
			}
		}
		return got, byName
	}

	got, models := get(nil)
	assert.Equal(t, map[string][]string{"qwen": {big}, "old": {small}}, got.ModelsByFamily)
	first := models[big]
	assert.Equal(t, []string{"35B", "3B", "Q4_K, Q8_0", "19.56 GB"}, []string{first.Params, first.ActiveParams, first.Quant, first.Size})
	assert.Equal(t, []string{"family", "params", "active_params"}, first.Guessed, "the hosts gave the rest")
	assert.Equal(t, 1, first.Level)
	assert.Equal(t, []string{"chat", "coding"}, first.Tasks)
	assert.True(t, *first.Images)
	states := func(model ModelSummary) map[string]string {
		by := map[string]string{}
		for i, h := range model.Hosts {
			assert.Equal(t, model.EndpointIDs[i], h.ID)
			by[h.Name] = h.State
		}
		return by
	}
	assert.Equal(t, map[string]string{"a": "loaded", "b": "loading", "c": "", "off": "offline"}, states(first))
	assert.Equal(t, []int64{262144, 100000}, []int64{first.Hosts[0].Context, first.Hosts[1].Context}, "the operator's limit counts")
	assert.Equal(t, "loading", first.Hosts[1].Paused)

	second := models[small]
	assert.Equal(t, map[string]string{"a": "installed", "b": "installed", "c": "", "off": "offline"}, states(second))
	assert.Equal(t, []string{"8B", "", "", ""}, []string{second.Params, second.ActiveParams, second.Quant, second.Size}, "nothing is made up")
	assert.Equal(t, []string{"chat"}, second.Tasks)

	_, models = get(&domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"b": {}}})
	first = models[big]
	assert.Equal(t, []string{"b"}, first.Endpoints)
	assert.Equal(t, ModelExtras{ActiveParams: "3B", Guessed: []string{"family", "params", "active_params", "quant"}}, first.ModelExtras, "a client gets what the name says")
	assert.Equal(t, "UD-Q4_K_XL", first.Quant)
	assert.Empty(t, first.Size)
}

// A host that is off and has not been asked since this start still shows what it last said.
func TestModelsStatus_RememberedQuantAndContext(t *testing.T) {
	const big = "Qwen9-35B-A3B-UD-Q4_K_XL"
	off := &domain.Endpoint{Name: "off", URLString: "http://off", Status: domain.StatusOffline, Availability: domain.NewAvailability(nil, false, 0)}
	off.Availability.Remember(time.Now().Add(-time.Hour))
	off.Availability.RememberShown([]domain.ShownModel{{Name: big, Quant: "Q4_K", Context: 4096}})
	seen := &domain.EndpointModels{Models: []*domain.ModelInfo{{Name: big, LastSeen: time.Now()}}}
	log := &mockStyledLogger{}
	app := &Application{
		Config: config.DefaultConfig(), logger: log,
		repository:    &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return []*domain.Endpoint{off} }},
		modelRegistry: &extrasRegistry{models: map[string]*domain.EndpointModels{off.URLString: seen}},
	}
	app.liveNaming.Store(newModelNaming(app.Config, nil, log))

	quant := func() (string, int64, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/internal/status/models?catalogue=true", nil)
		w := httptest.NewRecorder()
		app.modelsStatusHandler(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		var got ModelStatusResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.Len(t, got.RecentModels, 1)
		model := got.RecentModels[0]
		require.Len(t, model.Hosts, 1)
		return model.Quant, model.Hosts[0].Context, model.Hosts[0].Quant
	}

	whole, context, perHost := quant()
	assert.Equal(t, "Q4_K", perHost)
	assert.EqualValues(t, 4096, context)
	assert.Equal(t, "Q4_K", whole)

	// It comes up and says another context: the new one is shown, and the old one is gone.
	off.Status = domain.StatusHealthy
	off.Availability.SetInstalled([]domain.InstalledModel{{Name: big, Quant: "Q8_0", Context: 2048}})
	off.Availability.Recalled()
	whole, context, perHost = quant()
	assert.Equal(t, "Q8_0", perHost)
	assert.EqualValues(t, 2048, context)
	assert.Equal(t, "Q8_0", whole)
}

func TestHashModelExtras_SeesAChangeOfState(t *testing.T) {
	hash := func(state string) string {
		return hashModelStatusResponse(&ModelStatusResponse{RecentModels: []ModelSummary{{Name: "m", Hosts: []ModelHost{{Name: "a", State: state}}}}})
	}
	assert.NotEqual(t, hash(modelLoaded), hash(modelInstalled))
}
