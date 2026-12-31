package services

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// The strategy asks the discovery service for endpoints, which has to be the real one,
// and has to know that a request came from a peer.
func TestDiscoveryService_DiscoveryRoutingStrategy(t *testing.T) {
	for _, unifier := range []bool{true, false} {
		cfg := config.DefaultConfig()
		cfg.Discovery.ModelDiscovery.Enabled = false
		priority := 1
		cfg.Discovery.Static.Endpoints = []config.EndpointConfig{{
			Name: "a", URL: "http://127.0.0.1:1", Priority: &priority, Peer: true, CheckInterval: 5e9, CheckTimeout: 1e9,
		}}
		cfg.ModelRegistry.EnableUnifier = unifier
		cfg.ModelRegistry.RoutingStrategy.Type = "discovery"
		cfg.ModelRegistry.RoutingStrategy.Options.DiscoveryRefreshOnMiss = true
		cfg.ModelRegistry.RoutingStrategy.Options.FallbackBehavior = constants.FallbackBehaviorAll

		s := NewDiscoveryService(&cfg.Discovery, &cfg.ModelRegistry, nil, discoveryTestLogger(t))
		require.NoError(t, s.Start(t.Context()))
		all, err := s.endpointRepo.GetAll(t.Context())
		require.NoError(t, err)
		require.Len(t, all, 1)
		up := *all[0]
		up.Status = domain.StatusHealthy
		require.NoError(t, s.endpointRepo.UpdateEndpoint(t.Context(), &up))

		got, decision, _ := s.registry.GetRoutableEndpointsForModel(t.Context(), "unknown", nil)
		require.NotNil(t, decision)
		assert.Len(t, got, 1)
		got, _, _ = s.registry.GetRoutableEndpointsForModel(domain.WithViaOlla(t.Context()), "unknown", nil)
		assert.Empty(t, got, "a peer's request must not go back to a peer")
		_ = s.Stop(t.Context())
	}
}

// A host that is out for a moment keeps the chats pinned to it, also when another one is lost.
func TestDiscoveryService_PurgeSparesWhatIsBrieflyOut(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	cfg := config.DefaultConfig()
	cfg.Discovery.ModelDiscovery.Enabled = false
	cfg.Discovery.Static.Endpoints = nil
	priority := 1
	for name, url := range map[string]string{"lost": "http://127.0.0.1:1", "brief": host.URL} {
		cfg.Discovery.Static.Endpoints = append(cfg.Discovery.Static.Endpoints, config.EndpointConfig{
			Name: name, URL: url, Priority: &priority, CheckInterval: time.Hour, CheckTimeout: time.Second,
		})
	}
	s := NewDiscoveryService(&cfg.Discovery, &cfg.ModelRegistry, nil, discoveryTestLogger(t))
	require.NoError(t, s.Start(t.Context()))
	defer func() { _ = s.Stop(t.Context()) }()
	alive := make(chan int, 9)
	s.SetPurgeDeadEndpointsFn(func(endpoints []*domain.Endpoint) {
		if len(endpoints) == 1 {
			assert.Equal(t, "brief", endpoints[0].Name)
		}
		alive <- len(endpoints)
	})
	host.Close()
	for _, want := range []int{1, 0} {
		require.NoError(t, s.healthChecker.RunHealthCheck(t.Context(), false))
		select {
		case got := <-alive:
			assert.Equal(t, want, got)
		case <-time.After(10 * time.Second):
			t.Fatal("nothing purged")
		}
	}
}
