package discovery

import (
	"cmp"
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

type recordingSink struct {
	reports []*domain.FleetReport
	loaded  map[string][]string
	starts  []string
	used    []string
	others  []string // the models that others have used, "*" for whatever is loaded
	idle    []time.Time
	watches bool
	forgets int
	mu      sync.Mutex
}

func (s *recordingSink) SetLoaded(endpointURL string, models []string, _ time.Time, starting ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded[endpointURL], s.starts = models, starting
}

func (s *recordingSink) SetFleet(_ string, report *domain.FleetReport, _ time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, report)
	return false
}

func (s *recordingSink) FleetStale(string) {}

func (s *recordingSink) Forget(string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgets++
}

func TestLoadedModelsPoller(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		status int
		want   []string
		ok     bool
	}{
		{"loaded and starting count, stopping does not", `{"running":[{"model":"a","state":"ready"},{"model":"b","state":"starting"},{"model":"c","state":"stopping"}]}`, 200, []string{"a", "b"}, true},
		{"nothing loaded", `{"running":[]}`, 200, []string{}, true},
		{"wrong document", `{"data":[]}`, 200, nil, false},
		{"not JSON", `<html>`, 200, nil, false},
		{"error status", `{"running":[]}`, 401, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var auth, path string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth, path = r.Header.Get("Authorization"), r.URL.Path
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			repo := NewStaticEndpointRepository()
			require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{
				Name: "one", URL: server.URL + "/base", Type: "openai-compatible", LoadedModelsURL: "/running", MaxActive: 3,
				Auth: &config.AuthConfig{Type: "bearer", Token: "tok"},
			}}))
			endpoints, err := repo.GetAll(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 3, endpoints[0].MaxActive)

			sink := &recordingSink{loaded: map[string][]string{}}
			poller := NewLoadedModelsPoller(repo, sink, createTestLogger())

			// Not routable yet, so not polled. What it held is only forgotten once it counts as
			// lost, because an outage may be over in a moment.
			endpoints[0].Availability.NoteCheck(false, false)
			poller.pollAll(t.Context())
			assert.Zero(t, sink.forgets)
			endpoints[0].Availability.NoteCheck(false, false)
			poller.pollAll(t.Context())
			assert.Equal(t, 1, sink.forgets)
			assert.Empty(t, path)

			endpoints[0].Status = domain.StatusHealthy
			require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoints[0]))
			poller.pollAll(t.Context())
			got, ok := sink.loaded[endpoints[0].URLString]
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
			if len(tt.want) > 1 {
				assert.Equal(t, []string{"b"}, sink.starts, "the other can answer")
			}
			assert.Equal(t, "Bearer tok", auth)
			assert.Equal(t, "/base/running", path)
		})
	}
}

func TestLoadedModelsPoller_StopIsSafe(t *testing.T) {
	poller := NewLoadedModelsPoller(NewStaticEndpointRepository(), &recordingSink{}, createTestLogger())
	poller.Stop()
	poller.Stop()

	poller = NewLoadedModelsPoller(NewStaticEndpointRepository(), &recordingSink{}, createTestLogger())
	poller.Start()
	poller.Stop()
	poller.Stop()
}

func (s *recordingSink) WatchesOthers(string) bool { return s.watches }

func (s *recordingSink) NoteOthers(_, model string, _ time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.others = append(s.others, cmp.Or(model, "*"))
}

func (s *recordingSink) NoteIdle(_ string, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idle = append(s.idle, since)
}

func (s *recordingSink) NoteUse(_ string, models []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used = append(s.used, models...)
}
