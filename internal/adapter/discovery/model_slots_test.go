package discovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestModelServerURL(t *testing.T) {
	local := func(host string) bool { return host == "10.0.0.5" }
	for _, tt := range []struct{ endpoint, proxy, want string }{
		{"http://127.0.0.1:8080", "http://localhost:5801", "http://localhost:5801"},
		{"http://localhost:8080", "http://[::1]:5801/", "http://[::1]:5801"},
		{"http://10.0.0.5:8080", "http://127.0.0.1:5801", "http://127.0.0.1:5801"},
		{"http://10.0.0.9:8080", "http://10.0.0.9:5801/base", "http://10.0.0.9:5801/base"},
		{"http://10.0.0.9:8080", "http://localhost:5801", ""},
		{"http://10.0.0.9:8080", "http://10.0.0.1:5801", ""},
		{"http://127.0.0.1:8080", "http://169.254.169.254", ""},
		{"http://127.0.0.1:8080", "http://localhost.example.com:80", ""},
		{"http://127.0.0.1:8080", "https://localhost:5801", ""},
		{"http://127.0.0.1:8080", "http://user@localhost:5801", ""},
		{"http://127.0.0.1:8080", "http://localhost:5801/?x=", ""},
		{"http://127.0.0.1:8080", "file:///etc/passwd", ""},
		{"http://127.0.0.1:8080", "", ""},
	} {
		u, err := url.Parse(tt.endpoint)
		require.NoError(t, err)
		got, err := modelServerURL(&domain.Endpoint{URL: u}, tt.proxy, local)
		assert.Equal(t, tt.want, got, tt.proxy)
		assert.Equal(t, tt.want == "", err != nil, tt.proxy)
	}
}

func TestPollModelSlots(t *testing.T) {
	slots, status, elsewhere := `[{"n_ctx":8000,"is_processing":true},{"n_ctx":4000,"is_processing":true}]`, 200, 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/capacity" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.Equal(t, "/slots", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"), "the key is for llama-swap only")
		w.Header().Set("Location", other.URL)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(slots))
	}))
	defer model.Close()
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/running", r.URL.Path, "anything else might load a model")
		_ = json.NewEncoder(w).Encode(map[string]any{"running": []map[string]string{
			{"model": "Big", "state": "ready", "proxy": model.URL}, {"model": "next", "state": "starting", "proxy": model.URL},
		}})
	}))
	defer swap.Close()

	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{
		Name: "one", URL: swap.URL, Type: "openai-compatible", LoadedModelsURL: "/running", ModelSlots: true,
		Auth: &config.AuthConfig{Type: "bearer", Token: "tok"},
	}}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	endpoint := endpoints[0]
	endpoint.Status = domain.StatusHealthy
	require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
	sink := &recordingSink{loaded: map[string][]string{}}
	poller := NewLoadedModelsPoller(repo, sink, createTestLogger())
	own := int64(0)
	poller.CountOwnRequests(func(string) int64 { return own })

	poller.pollAll(t.Context())
	assert.EqualValues(t, 2, endpoint.Availability.Others())
	assert.EqualValues(t, 4000, endpoint.Availability.ContextOf("Big"))
	assert.Equal(t, []string{"Big"}, sink.used)

	own, sink.used = 2, nil
	poller.pollAll(t.Context())
	assert.Zero(t, endpoint.Availability.Others())
	assert.Empty(t, sink.used)

	own = 0
	for _, failure := range []struct {
		body   string
		status int
	}{{"[]", http.StatusFound}, {"no", 200}, {"{}", 501}} {
		slots, status = failure.body, failure.status
		poller.pollAll(t.Context())
		assert.Zero(t, endpoint.Availability.Others())
		assert.Equal(t, []string{"Big", "next"}, sink.loaded[endpoint.URLString], "the list itself is still good")
	}
	assert.Zero(t, elsewhere, "no redirect is followed")
}

func TestValidateModelSlots(t *testing.T) {
	for want, cfg := range map[string]config.EndpointConfig{
		"":                   {ModelSlots: true, LoadedModelsURL: "/running"},
		"loaded_models_url":  {ModelSlots: true},
		"llama-swap":         {ModelSlots: true, LoadedModelsURL: "/health", LoadedModelsFormat: domain.LoadedModelsSaguaro},
		"either model_slots": {ModelSlots: true, LoadedModelsURL: "/running", SlotsURL: "/slots"},
	} {
		err := validateModelSlots(&cfg)
		if want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, want)
		}
	}
}

func TestHoldOfAnEndedProcess(t *testing.T) {
	if !seesAllProcesses() {
		t.Skip("holds never end this way in a container")
	}
	host, err := os.Hostname()
	require.NoError(t, err)
	ended := exec.Command("true")
	require.NoError(t, ended.Run())
	stat, err := os.ReadFile("/proc/self/stat")
	require.NoError(t, err)
	started := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))[19]
	gone, alive := strconv.Itoa(ended.Process.Pid), strconv.Itoa(os.Getpid())

	for text, want := range map[string]bool{
		`{"host":"` + host + `","pid":` + gone + `}`:                                true,
		`{"host":"` + host + `","pid":` + alive + `}`:                               false,
		`{"host":"` + host + `","pid":` + alive + `,"pid_start":` + started + `}`:   false,
		`{"host":"` + host + `","pid":` + alive + `,"pid_start":"` + started + `"}`: false,
		`{"host":"` + host + `","pid":` + alive + `,"pid_start":null}`:              false,
		`{"host":"` + host + `","pid":` + alive + `,"pid_start":1}`:                 true, // the ID was used again
		`{"host":"another","pid":` + gone + `}`:                                     false,
		`{"pid":` + gone + `}`:                                                      false,
		`{"host":"` + host + `"}`:                                                   false,
		`{"host":"` + host + `","pid":0}`:                                           false,
		`pid ` + gone:                                                               false,
	} {
		assert.Equal(t, want, holderIsGone([]byte(text)), text)
		dir := t.TempDir()
		write(t, dir+"/x.json", text)
		assert.Len(t, holdFinder([]string{dir})(), map[bool]int{true: 0, false: 1}[want], text)
	}
}
