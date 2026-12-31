package discovery

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestParseInstalled(t *testing.T) {
	assert.Nil(t, parseInstalled([]byte(saguaroModels), 0), "an older version")
	assert.Nil(t, parseInstalled([]byte(`<html>`), 0))
	got := parseInstalled([]byte(`{"object":"list","data":[
		{"id":"A","loaded":true,"context_length":1000,"context_advised":800,"slots":4,"images":true,"quant":"q4","load_s":61.5,"new":{}},
		{"id":"B","loaded":false,"context_length":2000,"params":" 7B ","size_bytes":4000},
		{"id":"C","loaded":false,"params":1530000000},{"id":"D","loaded":false,"params":{"odd":1}}]}`), 0)
	assert.Equal(t, []domain.InstalledModel{
		{Name: "A", Loaded: true, Context: 800, Slots: 4, Images: new(true), Quant: "q4", LoadTime: 61500 * time.Millisecond},
		{Name: "B", Context: 2000, Unproven: true, Params: "7B", Size: 4000},
		{Name: "C", Params: "1.5B", Unproven: true}, {Name: "D", Unproven: true},
	}, got)
}

func TestAskInstalled(t *testing.T) {
	saguaro := &domain.Endpoint{LoadedModelsFormat: domain.LoadedModelsSaguaro}
	assert.Equal(t, "http://h/v1/models?installed=1&x=y", askInstalled(saguaro, "http://h/v1/models?x=y"))
	assert.Equal(t, "http://h/v1/models", askInstalled(&domain.Endpoint{}, "http://h/v1/models"))
}

// An empty list from a starting Saguaro takes nothing away, but what it does list is believed.
func TestDiscoverEndpoint_KeepsModelsOfAStartingSaguaro(t *testing.T) {
	factory, err := profile.NewFactory("../../../config/profiles")
	require.NoError(t, err)
	const m = `{"id":"m"},{"id":"alias","alias_of":"m"}`
	loaded, unloaded := domain.BackendState{Loaded: []string{"m"}}, domain.BackendState{}
	for name, tt := range map[string]struct {
		then    string // what it lists after m
		state   domain.BackendState
		backend string
		held    bool
		want    []string
	}{
		"unloaded, lists none":             {state: unloaded, want: []string{"m", "alias"}},
		"unloaded, has another":            {then: `{"id":"n","status":{"value":"unloaded"}}`, state: unloaded, want: []string{"n"}},
		"held, has another":                {then: `{"id":"n"}`, state: domain.BackendState{Loaded: []string{"n"}}, held: true, want: []string{"n"}},
		"held, lists none":                 {state: loaded, held: true, want: []string{"m", "alias"}},
		"updating, has another":            {then: `{"id":"n"}`, state: domain.BackendState{Paused: "updating"}, want: []string{"n"}},
		"loading":                          {state: domain.BackendState{Paused: "loading"}, want: []string{"m", "alias"}},
		"not yet known to be unloaded":     {state: loaded, want: []string{"m", "alias"}},
		"loading another":                  {then: `{"id":"n"}`, state: domain.BackendState{Paused: "loading"}, want: []string{"n", "m", "alias"}},
		"running another":                  {then: `{"id":"n"}`, state: domain.BackendState{Loaded: []string{"n"}}, want: []string{"n"}},
		"running it under other names":     {then: `{"id":"M"}`, state: loaded, want: []string{"M"}},
		"unloaded, lists what it has":      {then: `{"id":"n","loaded":false}`, state: unloaded, want: []string{"n"}},
		"another backend that lists none":  {backend: "openai-compatible", state: unloaded, want: []string{}},
		"another backend that lists fewer": {backend: "openai-compatible", then: `{"id":"m"}`, state: unloaded, want: []string{"m"}},
	} {
		t.Run(name, func(t *testing.T) {
			list := m
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"object":"list","data":[` + list + `]}`))
			}))
			defer srv.Close()
			repo, hold := newRealProfileRepo(t), t.TempDir()+"/hold"
			require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "s", URL: srv.URL, Type: cmp.Or(tt.backend, "saguaro"), HoldFiles: []string{hold}}}))
			all, err := repo.GetAll(t.Context())
			require.NoError(t, err)
			registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
			service := NewModelDiscoveryService(NewHTTPModelDiscoveryClient(factory, createTestLogger(), http.DefaultClient), repo, registry, DiscoveryConfig{Timeout: DefaultTimeout}, createTestLogger())
			require.NoError(t, service.DiscoverEndpoint(t.Context(), all[0]))
			require.Equal(t, []string{"m", "alias"}, registry.names[all[0].URLString])

			if tt.held {
				write(t, hold, "")
				require.Eventually(t, func() bool { return all[0].Availability.Paused() == "held" }, 10*time.Second, 10*time.Millisecond)
			}
			list, tt.state.At = tt.then, time.Now()
			all[0].Availability.SetBackend(tt.state)
			for range 2 {
				require.NoError(t, service.DiscoverEndpoint(t.Context(), all[0]))
				assert.Equal(t, tt.want, registry.names[all[0].URLString])
			}
		})
	}
}

// The Models page goes on showing what the filter keeps away.
func TestDiscoverEndpoint_StartingSaguaroWithFilter(t *testing.T) {
	list := `{"id":"m"},{"id":"m-uncut","alias_of":"m"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[` + list + `]}`))
	}))
	defer srv.Close()
	factory, err := profile.NewFactory("../../../config/profiles")
	require.NoError(t, err)
	repo := newRealProfileRepo(t)
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "s", URL: srv.URL, Type: "saguaro", ModelFilter: &domain.FilterConfig{Exclude: []string{"*-uncut"}}}}))
	all, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	service := NewModelDiscoveryService(NewHTTPModelDiscoveryClient(factory, createTestLogger(), http.DefaultClient), repo, registry, DiscoveryConfig{Timeout: DefaultTimeout}, createTestLogger())
	for range 3 {
		require.NoError(t, service.DiscoverEndpoint(t.Context(), all[0]))
		assert.Equal(t, []string{"m"}, registry.names[all[0].URLString])
		assert.Equal(t, []string{"m-uncut"}, namesOf(all[0].Availability.KeptAway()))
		list = ""
		all[0].Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "loading"})
	}
}

func TestKeepWhileAway_LoadingFromTheStart(t *testing.T) {
	host := &domain.Endpoint{LoadedModelsFormat: domain.LoadedModelsSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	assert.Empty(t, keepWhileAway(host, nil, nil), "nothing is known yet")
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Runs: "M"})
	assert.Equal(t, []string{"M"}, namesOf(keepWhileAway(host, nil, nil)))
	last := []*domain.ModelInfo{{Name: "m"}, {Name: "alias"}}
	assert.Equal(t, []string{"m", "alias"}, namesOf(keepWhileAway(host, last, nil)))
}

func TestCapacityReport_Additions(t *testing.T) {
	capacity, err := parseCapacity(200, []byte(`{"format":1,"state":"ready","quant":"q4","images":false,"idle_s":90,"queued":3}`))
	require.NoError(t, err)
	now := time.Now()
	report := capacity.report(now)
	assert.Equal(t, now.Add(-90*time.Second), report.idleSince)
	assert.EqualValues(t, 3, report.queued)
	assert.Equal(t, domain.ModelTraits{Images: new(false), Quant: "q4"}, report.traits)
}
