package services

import (
	"testing"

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
