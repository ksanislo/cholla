package handlers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestPlaces(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	require.NoError(t, os.WriteFile(hold, []byte("secret reason"), 0o600))
	repo := discovery.NewStaticEndpointRepository()
	add := func(name string, places int) config.EndpointConfig {
		return config.EndpointConfig{Name: name, URL: "http://" + name + ".example:1", Type: "openai-compatible", MaxActive: places, HealthCheckURL: "/", ModelURL: "/"}
	}
	held, sleepy, peer := add("held", 4), add("only-loaded", 4), add("peer", 0)
	held.HoldFiles = []string{hold}
	sleepy.OnlyWhenLoaded, sleepy.LoadedModelsURL = true, "/running"
	peer.Peer = true
	require.NoError(t, repo.LoadFromConfig(t.Context(), []config.EndpointConfig{
		add("full-limit", 8), add("own-limit", 8), add("no-limit", 0), add("down", 4), add("loading", 4), add("failed", 4),
		add("unloaded", 3), add("hidden", 50), held, sleepy, peer,
	}))
	endpoints, err := repo.GetAll(domain.WithPausedEndpoints(t.Context()))
	require.NoError(t, err)
	byName := map[string]*domain.Endpoint{}
	keychain := map[string]domain.ClientCredential{}
	for _, endpoint := range endpoints {
		byName[endpoint.Name] = endpoint
		endpoint.Status = domain.StatusHealthy
		if endpoint.Name == "down" {
			endpoint.Status = domain.StatusOffline
		}
		require.NoError(t, repo.UpdateEndpoint(t.Context(), endpoint))
		if endpoint.Name != "hidden" {
			keychain[endpoint.Name] = domain.ClientCredential{Shared: true}
		}
	}
	keychain["own-limit"] = domain.ClientCredential{MaxConcurrent: 2}
	now := time.Now()
	byName["loading"].Availability.PauseBackend("loading")
	byName["failed"].Availability.PauseBackend("failed")
	for _, name := range []string{"unloaded", "only-loaded"} {
		byName[name].Availability.SetBackend(domain.BackendState{At: now})
	}

	log := &mockStyledLogger{}
	collector := stats.NewCollector(log)
	collector.RecordConnection(byName["held"], 1)
	app := &Application{
		Config: config.DefaultConfig(), repository: repo, statsCollector: collector, logger: log,
		peerFreeFn: func(*domain.Endpoint) (int, bool) { return 5, true },
		admissionStatsFn: func(_ context.Context, client *domain.Client) (domain.AdmissionStats, bool) {
			return domain.AdmissionStats{Waiting: 3, Clients: []domain.ClientLoad{{
				Name: "x", Running: 2, Endpoints: map[string]domain.ClientEndpointLoad{"peer": {Running: 2}},
			}}}, true
		},
	}
	via := false
	ask := func(client *domain.Client) (PlacesResponse, map[string]HostPlaces, string) {
		r := httptest.NewRequest("GET", placesPath, nil)
		ctx := r.Context()
		if via {
			ctx = domain.WithViaOlla(ctx)
		}
		if client != nil {
			r = r.WithContext(domain.WithClient(ctx, client))
		}
		w := httptest.NewRecorder()
		app.placesHandler(w, r)
		var response PlacesResponse
		body := w.Body.String()
		require.NoError(t, json.Unmarshal([]byte(body), &response), body)
		hosts := map[string]HostPlaces{}
		for _, host := range response.Hosts {
			hosts[host.Name] = host
		}
		return response, hosts, body
	}

	client := &domain.Client{Name: "x", Keychain: keychain, MaxConcurrent: 10, LeaveFree: 1}
	response, hosts, body := ask(client)
	for name, want := range map[string]struct {
		state  string
		places int64
	}{
		"full-limit": {"ready", 8}, "own-limit": {"ready", 2}, "no-limit": {"ready", -1}, "down": {"offline", 0},
		"loading": {"loading", 0}, "failed": {"offline", 0}, "unloaded": {"unloaded", 3}, "held": {"held", 0},
		"only-loaded": {"unloaded", 0}, "peer": {"ready", 7},
	} {
		got := int64(-1)
		if places := hosts[name].Places; places != nil {
			got = *places
		}
		assert.Equal(t, want.places, got, name)
		assert.Equal(t, want.state, hosts[name].State, name)
	}
	assert.EqualValues(t, 8+2+3+7, response.PlacesTotal)
	assert.EqualValues(t, 10-1, response.PlacesForYou)
	assert.EqualValues(t, 2, *response.Running)
	assert.Equal(t, 3, *response.Waiting)
	assert.EqualValues(t, 0, *hosts["held"].Running, "another client's request is not shown")
	for _, secret := range []string{"hidden", "secret", "example", hold} {
		assert.NotContains(t, body, secret)
	}
	via = true
	response, hosts, _ = ask(client)
	assert.NotContains(t, hosts, "peer", "what came through an Olla does not go on to another")
	assert.EqualValues(t, 8+2+3, response.PlacesTotal)
	via = false
	client.LeaveFree = 50
	response, _, _ = ask(client)
	assert.Zero(t, response.PlacesForYou, "not below nothing")

	drained := func() bool { _, hosts, _ := ask(client); return hosts["held"].Drained }
	assert.False(t, drained(), "a request is running")
	collector.RecordConnection(byName["held"], -1)
	assert.False(t, drained(), "nobody knows about others")
	byName["held"].Availability.SetBackend(domain.BackendState{At: now, OthersKnown: true, Others: 1})
	assert.False(t, drained(), "somebody else uses it")
	byName["held"].Availability.SetBackend(domain.BackendState{At: now, OthersKnown: true})
	assert.True(t, drained())

	_, hosts, _ = ask(nil)
	assert.Contains(t, hosts, "hidden", "without a client everything is shown")
	app.admissionStatsFn = nil
	response, _, _ = ask(client)
	assert.Nil(t, response.Running, "not counted is not 0")

	// A group is one limit over all of its clients, so it caps what this one is told too.
	grouped := *client
	grouped.LeaveFree = 0
	grouped.Group = &domain.LimitGroup{Name: "shared", MaxConcurrent: 3, Hosts: map[string]int{"own-limit": 1}}
	response, hosts, _ = ask(&grouped)
	assert.EqualValues(t, 3, response.PlacesForYou, "the group's own limit")
	assert.EqualValues(t, 1, *hosts["own-limit"].Places)
	client.LeaveFree = 1
	response, _, _ = ask(client)
	assert.EqualValues(t, 10-1, response.PlacesForYou, "one outside the group is not held back")
}
