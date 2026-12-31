package discovery

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func change(t *testing.T, repo *StaticEndpointRepository, generation uint64, configs ...config.EndpointConfig) *EndpointChange {
	t.Helper()
	c, err := repo.Prepare(t.Context(), configs, generation)
	require.NoError(t, err)
	c.MarkRemoved()
	c.Commit()
	return c
}

func byName(t *testing.T, repo *StaticEndpointRepository) map[string]*domain.Endpoint {
	t.Helper()
	all, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	found := make(map[string]*domain.Endpoint, len(all))
	for _, endpoint := range all {
		found[endpoint.Name] = endpoint
	}
	return found
}

func TestChange_KeepsWhatStays(t *testing.T) {
	entry := func(name, url string) config.EndpointConfig {
		return config.EndpointConfig{Name: name, URL: url, Type: "openai-compatible"}
	}
	a, b := entry("a", "http://192.0.2.1:1"), entry("b", "http://192.0.2.2:1")
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{a, b}))
	before := byName(t, repo)
	up := *before["a"]
	up.Status, up.LastChecked = domain.StatusHealthy, time.Now()
	require.NoError(t, repo.UpdateEndpoint(t.Context(), &up))

	same, err := repo.Prepare(t.Context(), []config.EndpointConfig{a, b}, 1)
	require.NoError(t, err)
	assert.Empty(t, len(same.Added)+len(same.Changed)+len(same.Removed))

	_, err = repo.Prepare(t.Context(), []config.EndpointConfig{a, {Name: "c", URL: "http://192.0.2.3:1", Auth: &config.AuthConfig{Type: "bearer"}}}, 1)
	require.Error(t, err)
	assert.Len(t, byName(t, repo), 2, "nothing has changed")

	limited, moved := a, entry("b", "http://192.0.2.9:1")
	limited.MaxActive, limited.OnlyWhenLoaded, limited.LoadedModelsURL = 3, true, "/running"
	limited.ModelFilter = &domain.FilterConfig{Exclude: []string{"x*"}}
	got := change(t, repo, 1, limited, moved)
	require.Len(t, got.Changed, 1)
	assert.Len(t, got.NewFilter, 1)
	assert.Empty(t, got.NewListing)
	require.Len(t, got.Added, 1)
	require.Len(t, got.Removed, 1)
	now := byName(t, repo)
	assert.Equal(t, domain.StatusHealthy, now["a"].Status)
	assert.Equal(t, 3, now["a"].MaxActive)
	assert.Same(t, before["a"].Availability, now["a"].Availability)
	assert.True(t, before["a"].Availability.OnlyWhenLoaded(), "also for requests that have the endpoint as it was")
	assert.Zero(t, now["a"].Since)
	assert.True(t, before["b"].Availability.Removed())
	assert.NotSame(t, before["b"].Availability, now["b"].Availability)
	assert.Equal(t, uint64(1), now["b"].Since)

	// Back under the first URL it is a new one, and a late check of the old one is not for it.
	change(t, repo, 2, limited, b)
	late := *before["b"]
	late.Status, late.LastChecked = domain.StatusHealthy, time.Now()
	require.Error(t, repo.UpdateEndpoint(t.Context(), &late))
	assert.NotEqual(t, domain.StatusHealthy, byName(t, repo)["b"].Status)

	old, err := repo.GetAll(domain.WithGeneration(t.Context(), 1))
	require.NoError(t, err)
	assert.Len(t, old, 1, "a request from before does not see it")
}

// A list that is being read while its endpoint is removed must not bring its models back, and
// one read with an old filter must go by the new one.
func TestChange_ModelsOfAListInFlight(t *testing.T) {
	asked, answer := make(chan struct{}, 9), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		<-answer
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"},{"id":"x"}]}`))
	}))
	defer server.Close()
	entry := config.EndpointConfig{Name: "a", URL: server.URL, Type: "openai-compatible"}
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{entry}))
	registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
	service := NewModelDiscoveryService(NewHTTPModelDiscoveryClient(createTestProfileFactory(t), createTestLogger(), http.DefaultClient), repo, registry, DiscoveryConfig{Timeout: DefaultTimeout}, createTestLogger())
	discover := func() chan error {
		done := make(chan error, 1)
		endpoint := byName(t, repo)["a"]
		go func() { done <- service.DiscoverEndpoint(t.Context(), endpoint) }()
		<-asked
		return done
	}

	done := discover()
	filtered := entry
	filtered.ModelFilter = &domain.FilterConfig{Exclude: []string{"x"}}
	service.MembersChanged(t.Context(), change(t, repo, 1, filtered))
	answer <- struct{}{}
	require.NoError(t, <-done)
	assert.Equal(t, []string{"m"}, registry.names[server.URL])

	service.MembersChanged(t.Context(), change(t, repo, 2, entry))
	assert.ElementsMatch(t, []string{"m", "x"}, registry.names[server.URL], "without asking the host again")

	done = discover()
	calls := registry.calls
	service.MembersChanged(t.Context(), change(t, repo, 3))
	answer <- struct{}{}
	require.NoError(t, <-done)
	assert.Equal(t, calls, registry.calls)
	assert.Empty(t, service.listings.byURL)
}

// The open request to a peer ends with the peer, and begins anew with another token.
func TestChange_OpenPeerRequest(t *testing.T) {
	open, closed := make(chan string, 9), make(chan struct{}, 9)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("after") {
			open <- r.Header.Get("Authorization")
			<-r.Context().Done()
			closed <- struct{}{}
			return
		}
		_, _ = w.Write([]byte(`{"version":1,"revision":"one"}`))
	}))
	defer server.Close()
	entry := func(token string) config.EndpointConfig {
		return config.EndpointConfig{Name: "p", URL: server.URL, Peer: true, Auth: &config.AuthConfig{Type: "bearer", Token: token}}
	}
	repo := NewStaticEndpointRepository()
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{entry("one")}))
	endpoint := byName(t, repo)["p"]
	endpoint.Status = domain.StatusHealthy
	require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
	poller := NewLoadedModelsPoller(repo, nil, createTestLogger())
	poller.Start()
	defer poller.Stop()
	assert.Equal(t, "Bearer one", <-open)
	change(t, repo, 1, entry("two"))
	poller.MembersChanged()
	<-closed
	assert.Equal(t, "Bearer two", <-open)
	change(t, repo, 2)
	poller.MembersChanged()
	<-closed
	poller.Stop()
	assert.Empty(t, poller.watches)
	assert.Empty(t, poller.known)
	assert.Empty(t, poller.patience)
	_, known := poller.revisions.Load(server.URL)
	assert.False(t, known)
}
