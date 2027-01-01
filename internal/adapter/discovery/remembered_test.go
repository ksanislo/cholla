package discovery

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util/statefolder"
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
	kept := NewRemembered(statefolder.New(folder))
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
	kept.Close()
	kept = NewRemembered(statefolder.New(folder))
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
	kept.Close()
	kept = NewRemembered(statefolder.New(folder))
	require.NoError(t, kept.Restore(t.Context(), s, endpoints))
	assert.ElementsMatch(t, []string{"big", "secret"}, listed(s, endpoints[0]))
	assert.True(t, endpoints[1].Availability.RememberedFrom().IsZero())

	require.NoError(t, os.WriteFile(kept.path, []byte("[{"), 0o600))
	s, endpoints = began(nil, "host")
	kept.Close()
	kept = NewRemembered(statefolder.New(folder))
	require.Error(t, kept.Restore(t.Context(), s, endpoints))
	require.NoError(t, kept.Save(s, endpoints), "a damaged file is no reason to stop")
	require.NoError(t, s.register(t.Context(), endpoints[0], []*domain.ModelInfo{{Name: "big"}}))
	require.NoError(t, kept.Save(s, endpoints))
	aside, err := os.ReadFile(filepath.Join(folder, damagedFile))
	require.NoError(t, err)
	assert.Equal(t, "[{", string(aside))
	text, err := os.ReadFile(kept.path)
	require.NoError(t, err)
	assert.Contains(t, string(text), "big")

	// Another Olla in the same folder reads what is there and writes nothing until this one ends.
	s, endpoints = began(nil, "host", "off", "peer")
	other := NewRemembered(statefolder.New(folder))
	require.ErrorIs(t, other.Restore(t.Context(), s, endpoints), statefolder.ErrInUse)
	assert.Equal(t, []string{"big"}, listed(s, endpoints[0]))
	require.NoError(t, s.register(t.Context(), endpoints[0], []*domain.ModelInfo{{Name: "others"}}))
	require.NoError(t, other.Save(s, endpoints))
	still, err := os.ReadFile(kept.path)
	require.NoError(t, err)
	assert.Equal(t, string(text), string(still))

	// Then it takes over what that one has found out meanwhile about hosts that say nothing here.
	s2, endpoints2 := began(nil, "host", "off", "peer", "gone")
	require.NoError(t, s2.register(t.Context(), endpoints2[1], []*domain.ModelInfo{{Name: "meanwhile"}}))
	require.NoError(t, s2.register(t.Context(), endpoints2[3], []*domain.ModelInfo{{Name: "not-here"}}))
	require.NoError(t, kept.Save(s2, endpoints2))
	kept.Close()
	endpoints[0].Availability.Recalled()
	for range 2 {
		require.NoError(t, other.Save(s, endpoints))
		text, err = os.ReadFile(kept.path)
		require.NoError(t, err)
		for want, is := range map[string]bool{"others": true, "meanwhile": true, `"big"`: false, "not-here": false} {
			assert.Equal(t, is, strings.Contains(string(text), want), want)
		}
	}
	require.NoError(t, s.register(t.Context(), endpoints[1], []*domain.ModelInfo{{Name: "itself"}}))
	require.NoError(t, other.Save(s, endpoints))
	text, err = os.ReadFile(kept.path)
	require.NoError(t, err)
	assert.Contains(t, string(text), "itself")
	assert.NotContains(t, string(text), "meanwhile")
	other.Close()

	// A host at another address may be another machine.
	s, endpoints = began(nil, "host")
	endpoints[0].URLString = "http://new.invalid"
	kept = NewRemembered(statefolder.New(folder))
	require.NoError(t, kept.Restore(t.Context(), s, endpoints))
	assert.Empty(t, listed(s, endpoints[0]))
	assert.True(t, endpoints[0].Availability.RememberedFrom().IsZero())
	kept.Close()
}

func TestAddressMark(t *testing.T) {
	t.Parallel()
	mark := func(address string) string { return addressMark(&domain.Endpoint{Name: "a", URLString: address}) }
	for address, same := range map[string][]string{
		"http://a.invalid":       {"http://a.invalid/", "HTTP://A.invalid:80", "http://a.invalid:80/"},
		"https://a.invalid/base": {"https://a.invalid:443/base/"},
		"http://[::1]":           {"http://[::1]:80/"},
	} {
		for _, other := range same {
			assert.Equal(t, mark(address), mark(other), other)
		}
	}
	for _, other := range []string{"http://a.invalid:443", "https://a.invalid", "http://a.invalid:8080", "http://a.invalid/base", "http://b.invalid"} {
		assert.NotEqual(t, mark("http://a.invalid"), mark(other), other)
	}
}

func TestRemembered_UnreadableStays(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("everybody may read here")
	}
	folder := t.TempDir()
	path := filepath.Join(folder, rememberedFile)
	require.NoError(t, os.WriteFile(path, []byte(`[{"name":"off"}]`), 0o600))
	require.NoError(t, os.Chmod(path, 0))
	endpoint := &domain.Endpoint{Name: "host", URLString: "http://host.invalid", Availability: domain.NewAvailability(nil, false, 0)}
	s := NewModelDiscoveryService(nil, &mockEndpointRepository{healthyEndpoints: []*domain.Endpoint{endpoint}},
		&listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}, DiscoveryConfig{}, createTestLogger())
	kept := NewRemembered(statefolder.New(folder))
	t.Cleanup(kept.Close)
	require.Error(t, kept.Restore(t.Context(), s, []*domain.Endpoint{endpoint}))
	require.NoError(t, s.register(t.Context(), endpoint, []*domain.ModelInfo{{Name: "m"}}))
	require.NoError(t, kept.Save(s, []*domain.Endpoint{endpoint}))
	require.NoError(t, os.Chmod(path, 0o600))
	text, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"off"}]`, string(text))
}
