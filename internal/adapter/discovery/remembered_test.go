package discovery

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestRemembered(t *testing.T) {
	t.Parallel()
	folder := filepath.Join(t.TempDir(), "state")
	began := func(filter *domain.FilterConfig, names ...string) (*ModelDiscoveryService, []*domain.Endpoint) {
		var endpoints []*domain.Endpoint
		for _, name := range names {
			endpoints = append(endpoints, &domain.Endpoint{Name: name, URLString: "http://" + name + ".invalid", Peer: name == "peer",
				LoadedModelsFormat: map[bool]string{true: domain.LoadedModelsSaguaro}[name == "host"], ModelFilter: filter, Availability: domain.NewAvailability(nil, false, 0)})
		}
		registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
		return NewModelDiscoveryService(nil, &mockEndpointRepository{healthyEndpoints: endpoints}, registry, DiscoveryConfig{}, createTestLogger()), endpoints
	}
	listed := func(s *ModelDiscoveryService, e *domain.Endpoint) []string {
		registry, _ := s.modelRegistry.(*listRegistry)
		return registry.names[e.URLString]
	}

	s, endpoints := began(nil, "host", "peer")
	size := "35B"
	endpoints[0].Availability.SetInstalled([]domain.InstalledModel{{Name: "big", Aliases: []string{"large"}, Loaded: true, Context: 4096}, {Name: "secret"}})
	require.NoError(t, s.register(t.Context(), endpoints[0], []*domain.ModelInfo{
		{Name: "secret"}, {Name: "big", Details: &domain.ModelDetails{ParameterSize: &size}, LastSeen: time.Now()},
	}))
	require.NoError(t, s.register(t.Context(), endpoints[1], []*domain.ModelInfo{{Name: "far"}, {Name: "coding", NameOnly: true}}))
	kept := NewRemembered(folder)
	require.NoError(t, kept.Save(s, endpoints))
	first, err := os.Stat(kept.path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), first.Mode().Perm())
	require.NoError(t, kept.Save(s, endpoints))
	second, err := os.Stat(kept.path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(first, second), "nothing new, nothing written")

	// The filter of now counts.
	s, endpoints = began(&domain.FilterConfig{Exclude: []string{"secret"}}, "host", "peer", "new")
	kept = NewRemembered(folder)
	require.NoError(t, kept.Restore(t.Context(), s, endpoints))
	host, peer := endpoints[0].Availability, endpoints[1].Availability
	assert.Equal(t, []string{"big"}, listed(s, endpoints[0]))
	assert.False(t, host.RememberedFrom().IsZero())
	assert.True(t, endpoints[2].Availability.RememberedFrom().IsZero())
	require.Len(t, host.NotLoaded(), 1, "nothing is known to be loaded")
	assert.EqualValues(t, 4096, host.NotLoaded()[0].Context)
	assert.Equal(t, []string{"large"}, host.NotLoaded()[0].Aliases)
	assert.True(t, peer.IsTaskName("coding"))
	assert.False(t, peer.IsTaskName("far"))

	// What a filter keeps away is not lost, and a host that is gone is.
	require.NoError(t, kept.Save(s, endpoints[:1]))
	s, endpoints = began(nil, "host", "peer")
	kept = NewRemembered(folder)
	require.NoError(t, kept.Restore(t.Context(), s, endpoints))
	assert.ElementsMatch(t, []string{"big", "secret"}, listed(s, endpoints[0]))
	assert.True(t, endpoints[1].Availability.RememberedFrom().IsZero())

	require.NoError(t, os.WriteFile(kept.path, []byte("[{"), 0o600))
	s, endpoints = began(nil, "host")
	kept = NewRemembered(folder)
	require.Error(t, kept.Restore(t.Context(), s, endpoints))
	require.NoError(t, kept.Save(s, endpoints), "a damaged file is no reason to stop")
}
