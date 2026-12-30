package discovery

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestRepository_ReturnsOnlyTheClientsEndpoints(t *testing.T) {
	repo := NewStaticEndpointRepository()
	var configs []config.EndpointConfig
	for _, name := range []string{"a", "b"} {
		configs = append(configs, config.EndpointConfig{Name: name, URL: "http://" + name + ".test", Type: "openai-compatible"})
	}
	require.NoError(t, repo.LoadFromConfig(t.Context(), configs))
	all, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	for _, endpoint := range all {
		endpoint.Status = domain.StatusHealthy
		require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
	}

	onlyB := &domain.Client{Name: "alice", Keychain: map[string]domain.ClientCredential{"b": {Shared: true}}}
	for name, tt := range map[string]struct {
		ctx  context.Context
		want []string
	}{
		"no client":      {t.Context(), []string{"a", "b"}},
		"client":         {domain.WithClient(t.Context(), onlyB), []string{"b"}},
		"empty keychain": {domain.WithClient(t.Context(), &domain.Client{Name: "bob"}), nil},
	} {
		for method, get := range map[string]func(context.Context) ([]*domain.Endpoint, error){
			"GetAll": repo.GetAll, "GetHealthy": repo.GetHealthy, "GetRoutable": repo.GetRoutable,
		} {
			t.Run(name+"/"+method, func(t *testing.T) {
				endpoints, err := get(tt.ctx)
				require.NoError(t, err)
				var got []string
				for _, endpoint := range endpoints {
					got = append(got, endpoint.Name)
				}
				assert.ElementsMatch(t, tt.want, got)
			})
		}
	}
}
