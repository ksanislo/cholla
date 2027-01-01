package discovery

import (
	"encoding/json"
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

// oldRememberedModel is rememberedModel as a gateway before the quant and context fields were
// there, to show that a file with them is still read.
type oldRememberedModel struct {
	*domain.ModelInfo
	NameOnly bool `json:"name_only,omitempty"`
}

// TestRememberedModel_Wire checks that the two new fields are left out when the host says
// nothing, and that a file either way is read by a gateway that knows only one of them.
func TestRememberedModel_Wire(t *testing.T) {
	t.Parallel()
	size := "35B"
	without := rememberedModel{ModelInfo: &domain.ModelInfo{Name: "m", Details: &domain.ModelDetails{ParameterSize: &size}}}
	text, err := json.Marshal([]rememberedModel{without})
	require.NoError(t, err)
	assert.Equal(t, `[{"last_seen":"0001-01-01T00:00:00Z","details":{"parameter_size":"35B"},"name":"m"}]`, string(text), "nothing is written that is unknown")

	with := rememberedModel{ModelInfo: &domain.ModelInfo{Name: "m"}, Quant: "Q4_K", Context: 4096}
	text, err = json.Marshal([]rememberedModel{with})
	require.NoError(t, err)
	assert.Contains(t, string(text), `"quant":"Q4_K"`)
	assert.Contains(t, string(text), `"context":4096`)

	// A gateway of today reads a file written with the fields, even one that knows neither.
	var old []oldRememberedModel
	require.NoError(t, json.Unmarshal(text, &old))
	require.Len(t, old, 1)
	assert.Equal(t, "m", old[0].Name)
	require.NotNil(t, old[0].ModelInfo)

	// And an older file, without them, is read as before.
	var back []rememberedModel
	require.NoError(t, json.Unmarshal([]byte(`[{"name":"m","details":{"parameter_size":"35B"}}]`), &back))
	require.Len(t, back, 1)
	require.NotNil(t, back[0].Details)
	assert.Equal(t, "35B", *back[0].Details.ParameterSize)
	assert.Empty(t, back[0].Quant)
	assert.Zero(t, back[0].Context)
}

// TestRemembered_QuantAndContext are written for a host that is on, and a look at it again
// writes nothing new.
func TestRemembered_QuantAndContext(t *testing.T) {
	t.Parallel()
	folder := filepath.Join(t.TempDir(), "state")
	began := func() (*ModelDiscoveryService, *domain.Endpoint) {
		endpoint := &domain.Endpoint{Name: "host", URLString: "http://host.invalid", Availability: domain.NewAvailability(nil, false, 0)}
		registry := &listRegistry{mockModelRegistry: &mockModelRegistry{}, names: map[string][]string{}}
		return NewModelDiscoveryService(nil, &mockEndpointRepository{healthyEndpoints: []*domain.Endpoint{endpoint}},
			registry, DiscoveryConfig{}, createTestLogger()), endpoint
	}
	s, endpoint := began()
	require.NoError(t, s.register(t.Context(), endpoint, []*domain.ModelInfo{{Name: "big"}}))
	endpoint.Availability.SetInstalled([]domain.InstalledModel{{Name: "big", Quant: "Q4_K", Context: 4096}})
	endpoint.Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: map[string]int64{"big": 8192}})
	kept := NewRemembered(statefolder.New(folder))
	t.Cleanup(kept.Close)
	require.NoError(t, kept.Save(s, []*domain.Endpoint{endpoint}))
	text, err := os.ReadFile(kept.path)
	require.NoError(t, err)
	var hosts []rememberedHost
	require.NoError(t, json.Unmarshal(text, &hosts))
	require.Len(t, hosts, 1)
	require.Len(t, hosts[0].Models, 1)
	// The host's own report is the newest of what it says.
	assert.Equal(t, "Q4_K", hosts[0].Models[0].Quant)
	assert.EqualValues(t, 8192, hosts[0].Models[0].Context)

	first, err := os.Stat(kept.path)
	require.NoError(t, err)
	require.NoError(t, kept.Save(s, []*domain.Endpoint{endpoint}))
	second, err := os.Stat(kept.path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(first, second), "nothing new, nothing written")

	// A host that is never asked again still shows what it said, and the file keeps it.
	kept.Close()
	s2, endpoint2 := began()
	kept = NewRemembered(statefolder.New(folder))
	require.NoError(t, kept.Restore(t.Context(), s2, []*domain.Endpoint{endpoint2}))
	assert.Equal(t, "Q4_K", endpoint2.Availability.ShownQuant("big"))
	assert.EqualValues(t, 8192, endpoint2.Availability.ShownContext("big"))
	assert.Empty(t, endpoint2.Availability.Quant("big"), "and no choice of a host may use it")
	assert.Zero(t, endpoint2.Availability.ContextOf("big"))
	require.NoError(t, kept.Save(s2, []*domain.Endpoint{endpoint2}))
	ext, err := os.ReadFile(kept.path)
	require.NoError(t, err)
	// A fresh slice, or the fields of the first decode stay and the check says nothing.
	var again []rememberedHost
	require.NoError(t, json.Unmarshal(ext, &again))
	require.Len(t, again[0].Models, 1)
	assert.Equal(t, "Q4_K", again[0].Models[0].Quant)
	assert.EqualValues(t, 8192, again[0].Models[0].Context)

	// A file that has neither field is read, and shows nothing.
	require.NoError(t, os.WriteFile(kept.path, []byte(`[{"seen":"2026-01-01T00:00:00Z","name":"host","at":"`+addressMark(endpoint)+`","models":[{"name":"big"}]}]`), 0o600))
	kept.Close()
	s3, endpoint3 := began()
	kept = NewRemembered(statefolder.New(folder))
	require.NoError(t, kept.Restore(t.Context(), s3, []*domain.Endpoint{endpoint3}))
	assert.Empty(t, endpoint3.Availability.ShownQuant("big"))
	assert.Zero(t, endpoint3.Availability.ShownContext("big"))
	require.NoError(t, kept.Save(s3, []*domain.Endpoint{endpoint3}))
	ext, err = os.ReadFile(kept.path)
	require.NoError(t, err)
	assert.NotContains(t, string(ext), "quant")
	assert.NotContains(t, string(ext), "context")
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
