package discovery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

type fleetSink struct {
	noSink
	reports   chan string
	asOf      chan time.Time
	stale     chan struct{}
	unsettled bool
}

func (s *fleetSink) SetFleet(_ string, report *domain.FleetReport, asOf time.Time) bool {
	s.reports <- report.Revision
	s.asOf <- asOf
	return s.unsettled
}

func (s *fleetSink) FleetStale(string) { s.stale <- struct{}{} }

func TestWatchPeer(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("after")+" "+r.URL.Query().Get("wait"))
		n := len(asked)
		mu.Unlock()
		switch n {
		case 1:
			_, _ = w.Write([]byte(`{"version":1,"revision":"one"}`))
		case 2:
			_, _ = w.Write([]byte(`{"version":1,"revision":"two","held_ms":999999}`))
		case 3:
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusBadGateway)
		case 4:
			_, _ = w.Write([]byte(`{"version":1}`))
		}
	}))
	defer server.Close()

	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "p", URL: server.URL, Peer: true}}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	endpoints[0].Status = domain.StatusHealthy
	require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoints[0]))
	url := endpoints[0].URLString

	sink := &fleetSink{reports: make(chan string, 9), asOf: make(chan time.Time, 9), stale: make(chan struct{}, 9)}
	poller := NewLoadedModelsPoller(repo, sink, createTestLogger())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	began := time.Now()
	poller.pollAll(ctx)
	assert.Equal(t, "one", <-sink.reports)
	assert.Equal(t, "two", <-sink.reports)
	<-sink.asOf
	asOf := <-sink.asOf
	assert.False(t, asOf.Before(began) || asOf.After(time.Now()), "a peer cannot claim to have held it for longer than it took")

	poller.pollAll(ctx)
	assert.True(t, poller.watching(url))
	assert.Empty(t, sink.reports, "it is not polled as well")
	close(release)
	<-sink.stale
	require.Eventually(t, func() bool { return !poller.watching(url) }, time.Second, time.Millisecond)
	poller.pollAll(ctx)
	assert.Empty(t, <-sink.reports)
	assert.False(t, poller.watching(url), "a peer without revisions is polled")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, " |one 300ms|two 20s| ", strings.Join(asked, "|"))
}

func TestWatchPeer_Ends(t *testing.T) {
	open := make(chan struct{}, 9)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("after") {
			open <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"version":1,"revision":"one"}`))
	}))
	defer server.Close()
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "p", URL: server.URL, Peer: true}}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	set := func(status domain.EndpointStatus) {
		endpoints[0].Status = status
		require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoints[0]))
	}
	set(domain.StatusHealthy)
	poller := NewLoadedModelsPoller(repo, noSink{}, createTestLogger())
	poller.pollAll(t.Context())
	<-open
	set(domain.StatusOffline)
	poller.pollAll(t.Context())
	assert.Empty(t, poller.watches, "nobody waits for a peer that is down")
	set(domain.StatusHealthy)
	poller.Start()
	<-open
	start := time.Now()
	poller.Stop()
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Empty(t, poller.watches)
}

func watchedPeer(t *testing.T, answer http.HandlerFunc) (*LoadedModelsPoller, *domain.Endpoint) {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "p", URL: server.URL, Peer: true}}))
	endpoints, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	return NewLoadedModelsPoller(repo, noSink{}, createTestLogger()), endpoints[0]
}

func TestFollow_Pace(t *testing.T) {
	t.Parallel()
	var asked atomic.Int64
	poller, endpoint := watchedPeer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"version":1,"revision":"r%d"}`, asked.Add(1))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*watchPace)
	defer cancel()
	require.Error(t, poller.follow(ctx, endpoint, "r0"))
	assert.LessOrEqual(t, asked.Load(), int64(10), "a peer that always has news")
	assert.Greater(t, asked.Load(), int64(1))
}
