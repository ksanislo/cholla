package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/core/domain"
)

// refusingSaguaro is a Saguaro that turns a request away before any header, with the body of
// one of the errors of 1.4.5-beta.3. hits counts what reached it.
func refusingSaguaro(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// The words of the "started" field, and noWord for a host that does not say, as those before
// 1.4.5 do not.
const (
	noWord  = ""
	saidYes = "true"
	saidNo  = "false"
)

// The codes of the errors of 1.4.5-beta.3.
const (
	noRoomCode   = "model_loading"
	switchedCode = "model_switched"
	stoppingCode = "server_stopping"
	crashedCode  = "engine_crashed"
)

// refusalBody is the error body that a Saguaro of that version sends for one of its codes.
func refusalBody(code, started string) string {
	said := ""
	if started != noWord {
		said = `,"started":` + started
	}
	return `{"error":{"code":"` + code + `","message":"what ` + code + ` means, in words","retryable":true` + said + `}}`
}

func saguaroEndpoint(name, urlStr string) *domain.Endpoint {
	endpoint := createTestEndpoint(name, urlStr, domain.StatusHealthy)
	endpoint.Type = domain.ProfileSaguaro
	endpoint.Availability = domain.NewAvailability(nil, false, 0)
	endpoint.Availability.SetInstalled([]domain.InstalledModel{{Name: "m", Loaded: true}})
	endpoint.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}})
	return endpoint
}

// TestRefusalBeforeHeaders_BothEngines sends a request to a Saguaro that has no room on its
// card and to a second host that answers. Only what the Saguaro says it had not begun with is
// given to another host; anything after the start, and a crash, goes to the client as it is.
func TestRefusalBeforeHeaders_BothEngines(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body string
		wantOther  int32
		want       int
	}{
		{"no room on the card, not begun", refusalBody(noRoomCode, saidNo), 1, http.StatusOK},
		{"no room on the card, begun", refusalBody(noRoomCode, saidYes), 0, http.StatusServiceUnavailable},
		{"no room on the card, no word on the start", refusalBody(noRoomCode, noWord), 0, http.StatusServiceUnavailable},
		{"the model was switched for another", refusalBody(switchedCode, saidNo), 1, http.StatusOK},
		{"the server is stopping", refusalBody(stoppingCode, saidNo), 1, http.StatusOK},
		{"the engine crashed", refusalBody(crashedCode, saidNo), 0, http.StatusServiceUnavailable},
	} {
		for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
			for _, stream := range []bool{false, true} {
				t.Run(engine+"/"+tt.name+streamingWord(stream), func(t *testing.T) {
					t.Parallel()
					refusing, hitsA := refusingSaguaro(t, tt.body)
					other, hitsB := healthyBackend(t)
					epA := saguaroEndpoint("a", refusing.URL)
					epB := createTestEndpoint("b", other.URL, domain.StatusHealthy)
					endpoints := []*domain.Endpoint{epA, epB}

					discovery := &mockDiscoveryService{endpoints: endpoints}
					collector := createTestStatsCollector()
					svc, err := NewFactory(collector, nil, createTestLogger()).Create(engine, discovery, newMockEndpointSelector(collector), &Configuration{})
					require.NoError(t, err)

					body := `{"model":"m"`
					if stream {
						body += `,"stream":true`
					}
					req, stats, rlog := createTestRequestWithBody(http.MethodPost, "/v1/chat/completions", body+`}`)
					w := httptest.NewRecorder()
					err = svc.ProxyRequestToEndpoints(req.Context(), w, req, endpoints, stats, rlog)
					require.NoError(t, err)

					assert.Equal(t, int32(1), hitsA.Load(), "the Saguaro was asked once")
					assert.Equal(t, tt.wantOther, hitsB.Load(), "another host was asked")
					assert.Equal(t, tt.want, w.Code)
					assert.Equal(t, domain.StatusHealthy, epA.Status, "a refusal is no outage")
					assert.False(t, epA.Availability.Swapping(), "no room on the card is no load")
					assert.False(t, epA.Availability.Withheld(), "and holds nothing")
				})
			}
		}
	}
}

func streamingWord(stream bool) string {
	if stream {
		return ", as a stream"
	}
	return ""
}

// TestRefusalWithNoOtherHost_BothEngines waits as any other refusal does when there is no
// other host to ask, and gives the Saguaro's own answer to the caller.
func TestRefusalWithNoOtherHost_BothEngines(t *testing.T) {
	t.Parallel()
	for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			refusing, hits := refusingSaguaro(t, refusalBody(noRoomCode, saidNo))
			epA := saguaroEndpoint("a", refusing.URL)
			endpoints := []*domain.Endpoint{epA}

			discovery := &mockDiscoveryService{endpoints: endpoints}
			collector := createTestStatsCollector()
			svc, err := NewFactory(collector, nil, createTestLogger()).
				Create(engine, discovery, newMockEndpointSelector(collector), &Configuration{})
			require.NoError(t, err)

			req, stats, rlog := createTestRequestWithBody(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`)
			w := httptest.NewRecorder()
			err = svc.ProxyRequestToEndpoints(req.Context(), w, req, endpoints, stats, rlog)

			refusal, ok := errors.AsType[*core.RefusalError](err)
			require.True(t, ok, "the refusal reaches the caller as it is: %v", err)
			assert.True(t, errors.Is(err, core.ErrUnavailable), err)
			assert.Equal(t, http.StatusServiceUnavailable, refusal.Status)
			assert.Contains(t, string(refusal.Body), noRoomCode)
			assert.Empty(t, w.Body.String(), "nothing of an answer went to the client")
			assert.Equal(t, int32(1), hits.Load(), "one ask, then the caller's own answer")
			assert.Equal(t, domain.StatusHealthy, epA.Status)
			assert.Empty(t, epA.Availability.Holds(), "the host is not paused")
		})
	}
}
