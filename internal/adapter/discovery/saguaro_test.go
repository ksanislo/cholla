package discovery

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// fakeSaguaro answers fixed bodies by path; a path without one is a 404.
type fakeSaguaro struct {
	bodies map[string]string
	asked  map[string]int
	health int
	mu     sync.Mutex
}

func (f *fakeSaguaro) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked[r.Method+" "+r.URL.Path]++
	body, ok := f.bodies[r.URL.Path]
	switch {
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	case r.URL.Path == "/health":
		w.WriteHeader(f.health)
	}
	_, _ = w.Write([]byte(body))
}

func saguaroPoller(t *testing.T, fake *fakeSaguaro, cfg config.EndpointConfig) (*LoadedModelsPoller, *recordingSink, *domain.Endpoint) {
	t.Helper()
	fake.asked = map[string]int{}
	if fake.health == 0 {
		fake.health = http.StatusOK
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	// The type itself needs the profile files, which unit tests do not load.
	cfg.Name, cfg.URL, cfg.Type = "s", server.URL, "openai-compatible"
	cfg.LoadedModelsURL, cfg.LoadedModelsFormat = "/health", domain.LoadedModelsSaguaro
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{cfg}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	endpoints[0].Status = domain.StatusHealthy
	require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoints[0]))
	sink := &recordingSink{loaded: map[string][]string{}}
	return NewLoadedModelsPoller(repo, sink, createTestLogger()), sink, endpoints[0]
}

const saguaroModels = `{"data":[{"id":"M"},{"id":"nick","alias_of":"M"},{"id":"x/other","alias_of":"else"}]}`

func TestPollSaguaro(t *testing.T) {
	const ok = `{"status":"ok","model":"M","unloaded":false}`
	const twoBusy = `[{"id":0,"is_processing":true},{"id":1,"is_processing":true},{"id":2,"is_processing":false}]`
	tests := []struct {
		name       string
		bodies     map[string]string
		wantLoaded []string
		wantPaused string
		health     int
		own        int64
		wantOthers int64
	}{
		{name: "loaded, with aliases", bodies: map[string]string{"/health": ok, "/v1/models": saguaroModels}, wantLoaded: []string{"M", "nick"}},
		{name: "unloaded", bodies: map[string]string{"/health": `{"status":"ok","model":"M","unloaded":true}`}},
		{name: "engine not running", bodies: map[string]string{"/health": ok, "/slots": `[]`}},
		{name: "loading", bodies: map[string]string{"/health": `{"status":"loading","model":"M"}`}, health: 503, wantPaused: "loading"},
		{name: "reloading", bodies: map[string]string{"/health": `{"status":"reloading","model":"M"}`}, wantPaused: "reloading"},
		{name: "requests from elsewhere", bodies: map[string]string{"/health": ok, "/slots": twoBusy}, own: 1, wantLoaded: []string{"M"}, wantOthers: 1},
		{name: "only its own", bodies: map[string]string{"/health": ok, "/slots": twoBusy}, own: 5, wantLoaded: []string{"M"}},
		{name: "slots of another shape", bodies: map[string]string{"/health": ok, "/slots": `{"error":"x"}`}, wantLoaded: []string{"M"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSaguaro{bodies: tt.bodies, health: tt.health}
			poller, sink, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
			poller.CountOwnRequests(func(string) int64 { return tt.own })
			poller.pollAll(t.Context())
			assert.Equal(t, tt.wantPaused, endpoint.Availability.Paused())
			assert.Equal(t, tt.wantLoaded, sink.loaded[endpoint.URLString])
			assert.Equal(t, tt.wantOthers, endpoint.Availability.Others())
			for request := range fake.asked {
				assert.Contains(t, []string{"GET /capacity", "GET /health", "GET /slots", "GET /v1/models"}, request)
			}
		})
	}
}

func TestPollSaguaro_AliasesAreRemembered(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M"}`, "/v1/models": saguaroModels}}
	poller, _, _ := saguaroPoller(t, fake, config.EndpointConfig{})
	for range 3 {
		poller.pollAll(t.Context())
	}
	assert.Equal(t, 1, fake.asked["GET /v1/models"])
}

// Before 1.4.5 only /health names the model of a Saguaro while that is loading.
func TestPollSaguaro_AsksForANewListOnceLoaded(t *testing.T) {
	fake := &fakeSaguaro{bodies: map[string]string{}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	for i, tt := range []struct {
		health string
		runs   string
		wanted bool
	}{
		{`{"status":"ok","model":"M","unloaded":true}`, "M", true},
		{`{"status":"ok","model":"M","unloaded":true}`, "M", false},
		{`{"status":"ok","model":"M"}`, "M", true},
		{`{"status":"ok","model":"M"}`, "M", false},
		{`{"status":"ok","model":"N"}`, "N", true},
		{`{"status":"loading","model":"N"}`, "N", false},
		{`{"status":"ok","model":"N"}`, "N", true},
	} {
		fake.bodies["/health"] = tt.health
		poller.pollAll(t.Context())
		assert.Equal(t, tt.wanted, endpoint.Availability.TakeListingWanted(), "step %d", i)
		assert.Equal(t, tt.runs, endpoint.Availability.Report().Runs, "step %d", i)
	}
}

func TestPollSaguaro_OnlyWhenLoaded(t *testing.T) {
	in := func(d time.Duration) string {
		return `{"models":[{"expires_at":"` + time.Now().Add(d).UTC().Format(time.RFC3339Nano) + `"}]}`
	}
	for _, tt := range []struct {
		name, ps string
		want     bool
	}{
		{"never unloads", `{"models":[{"expires_at":"0001-01-01T00:00:00Z"}]}`, true},
		{"unloads later", in(10 * time.Minute), true},
		{"unloads soon", in(30 * time.Second), false},
		{"still reading its weights", `{"models":[]}`, false},
		{"no usable answer", `<html>`, false},
		{"switched off, and idle_unload with no activity seen", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M"}`}}
			if tt.ps != "" {
				fake.bodies["/api/ps"] = tt.ps
			}
			poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{OnlyWhenLoaded: true, IdleUnload: 10 * time.Minute})
			assert.Empty(t, endpoint.Availability.Loaded([]string{"M"}), "unknown is not loaded")
			poller.pollAll(t.Context())
			assert.Equal(t, tt.want, len(endpoint.Availability.Loaded([]string{"M"})) == 1)
		})
	}
}

func TestParseSaguaroHealth_OtherServers(t *testing.T) {
	for body, status := range map[string]int{"OK": 200, `{}`: 200, `{"status":"ok"}`: 503, `{"status":"loading"}`: 502} {
		if _, err := parseSaguaroHealth(status, []byte(body)); err == nil {
			t.Errorf("%d %s must not be read as a Saguaro's", status, body)
		}
	}
}

func TestRepository_PausedEndpoints(t *testing.T) {
	repo := NewStaticEndpointRepository()
	hold := write(t, t.TempDir()+"/a.hold", "")
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{
		{Name: "held", URL: "http://a", Type: "openai-compatible", HoldFiles: []string{hold}},
		{Name: "free", URL: "http://b", Type: "openai-compatible"},
	}))
	all, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 2)
	for _, endpoint := range all {
		endpoint.Status = domain.StatusHealthy
		require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
	}
	for _, get := range []func() ([]*domain.Endpoint, error){
		func() ([]*domain.Endpoint, error) { return repo.GetHealthy(t.Context()) },
		func() ([]*domain.Endpoint, error) { return repo.GetRoutable(t.Context()) },
	} {
		got, err := get()
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "free", got[0].Name)
	}
	got, err := repo.GetHealthy(domain.WithPausedEndpoints(t.Context()))
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

// llama.cpp's own server says how busy it is, but has no list of loaded models.
func TestPollServerBySlotsAlone(t *testing.T) {
	fake := &fakeSaguaro{asked: map[string]int{}, health: http.StatusOK, bodies: map[string]string{
		"/slots":     `[{"id":0,"n_ctx":8192,"is_processing":true},{"id":1,"n_ctx":8192,"is_processing":true}]`,
		"/v1/models": `{"data":[{"id":"Tiny"}]}`,
	}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "s", URL: server.URL, Type: "openai-compatible", SlotsURL: "/slots"}}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	endpoint := endpoints[0]
	endpoint.Status = domain.StatusHealthy
	require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
	sink := &recordingSink{loaded: map[string][]string{}}
	poller := NewLoadedModelsPoller(repo, sink, createTestLogger())
	poller.CountOwnRequests(func(string) int64 { return 1 })

	_, known := endpoint.Availability.OthersKnown()
	assert.False(t, known, "not asked yet")
	poller.pollAll(t.Context())
	others, known := endpoint.Availability.OthersKnown()
	assert.True(t, known)
	assert.EqualValues(t, 1, others)
	assert.Equal(t, []string{"Tiny"}, sink.loaded[endpoint.URLString])
	assert.EqualValues(t, 8192, endpoint.Availability.ContextOf("tiny"))
	poller.pollAll(t.Context())
	assert.Equal(t, 1, fake.asked["GET /v1/models"], "the name does not change")
}
