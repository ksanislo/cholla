package handlers

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

type hostsRepository struct {
	domain.EndpointRepository
	hosts []*domain.Endpoint
}

func (r *hostsRepository) GetHealthy(ctx context.Context) ([]*domain.Endpoint, error) {
	return slices.DeleteFunc(slices.Clone(r.hosts), func(e *domain.Endpoint) bool {
		return e.Status != domain.StatusHealthy && !domain.IncludesUnavailable(ctx)
	}), nil
}

// Every task and alias has names for a longer context, unless such a name means something already.
func TestContextEndings(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte(`
ranking: [Best, Big, other-512]
tasks:
  coding: {at_least: Big, rank: 4, aliases: [Code, "chat-*"]}
  chat: {at_least: Big, context: 1000}
  other: Big
  coding-512: Best
  deep-256: Best
`))
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.DefaultModel, cfg.ModelAliases = "chat", map[string][]string{"CODE-1024": {"Best"}}
	host := &domain.Endpoint{Name: "a", URLString: "http://a", Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: map[string]int64{"big": 600 << 10, "best": 600 << 10}})
	peer := &domain.Endpoint{Name: "p", URLString: "http://p", Peer: true, Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
	has := &fleetRegistry{models: map[string][]string{"http://a": {"Best", "Big"}, "http://p": {"coding-256"}}}
	app := &Application{
		Config: cfg, logger: &mockStyledLogger{}, modelRegistry: has,
		repository: &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return []*domain.Endpoint{host, peer} }},
	}
	app.liveNaming.Store(newModelNaming(cfg, ranking, app.logger))
	app.renameModels(nil)
	context := func(name string) int64 {
		if rule := app.naming(t.Context()).levelRuleFor(name); rule != nil {
			return rule.Context
		}
		return -1
	}
	for name, want := range map[string]int64{
		"coding-256": 262144, "coding-1024": 1048576, "Code-512": 524288, "CODE-256": 262144, "default-512": 524288,
		"coding": 0, "chat": 1000, "default": 1000,
		"coding-512":     0,  // a task of its own
		"Code-1024":      -1, // a model alias
		"chat-512":       -1, // fits a pattern, as before
		"other-512":      -1, // a ranked model, even if no host has it now
		"deep-256-512":   -1,
		"coding-2048":    -1,
		"something-else": -1,
	} {
		assert.Equal(t, want, context(name), name)
	}
	rule := app.naming(t.Context()).levelRuleFor("Code-256")
	assert.Equal(t, "coding-256", rule.Task.Name, "counted with the task")
	assert.Equal(t, []any{4, int64(262144)}, []any{*rule.Task.Rank, rule.Task.Context})
	assert.Equal(t, []string{"Big", "Best"}, rule.Models)

	listed := app.listedAliases(t.Context(), "", nil)
	assert.Subset(t, listed, []string{"coding", "coding-256", "Code-512", "default-256"})
	assert.NotContains(t, listed, "coding-1024", "no host has the room")

	has.models["http://a"] = append(has.models["http://a"], "coding-256")
	assert.Equal(t, int64(-1), context("coding-256"), "a real model comes first")
	assert.Equal(t, int64(262144), context("Code-256"))
	assert.NotContains(t, app.listedAliases(t.Context(), "", nil), "coding-256", "it is in the list as a model")
}

func TestTasksWithAContext(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte(`
ranking: [Best, Big, Small]
tasks:
  short: Big
  long: {at_least: Big, context: 1000}
  huge: {at_least: Big, context: 9000}
`))
	require.NoError(t, err)
	host := func(name string, status domain.EndpointStatus, contexts map[string]int64) *domain.Endpoint {
		e := &domain.Endpoint{
			Name: name, URLString: "http://" + name, Status: status, LoadedModelsURLString: "http://" + name + "/health",
			Availability: domain.NewAvailability(nil, false, 0),
		}
		if contexts != nil {
			e.Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: contexts})
		}
		return e
	}
	up, down := domain.StatusHealthy, domain.StatusOffline
	small, large := map[string]int64{"big": 500}, map[string]int64{"big": 2000, "best": 500}
	for _, tt := range []struct {
		name, task string
		hosts      []*domain.Endpoint
		want       map[string][]string
		status     int
	}{
		{name: "any host", task: "short", hosts: []*domain.Endpoint{host("a", up, small), host("b", up, large)}, want: map[string][]string{"a": {"Big", "Best"}, "b": {"Big", "Best"}}},
		{name: "hosts and models with the room", task: "long", hosts: []*domain.Endpoint{host("a", up, small), host("b", up, large)}, want: map[string][]string{"b": {"Big"}}},
		{name: "nowhere", task: "huge", hosts: []*domain.Endpoint{host("a", up, small), host("b", up, large)}, status: http.StatusNotFound},
		{name: "on a host that is down", task: "long", hosts: []*domain.Endpoint{host("a", up, small), host("b", down, large)}, status: http.StatusServiceUnavailable},
		{name: "perhaps on one that was never seen", task: "huge", hosts: []*domain.Endpoint{host("a", up, small), host("b", down, nil)}, status: http.StatusServiceUnavailable},
		{name: "perhaps on one not asked yet", task: "huge", hosts: []*domain.Endpoint{host("a", up, small), host("b", up, nil)}, status: http.StatusServiceUnavailable},
		{name: "on none that stays silent", task: "long", hosts: []*domain.Endpoint{host("b", up, map[string]int64{})}, status: http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := &Application{
				Config: config.DefaultConfig(), logger: &mockStyledLogger{}, repository: &hostsRepository{hosts: tt.hosts},
				modelRegistry: &fleetRegistry{models: map[string][]string{"http://a": {"Best", "Big"}, "http://b": {"Best", "Big"}}},
			}
			app.liveNaming.Store(newModelNaming(app.Config, ranking, app.logger))
			quality := app.naming(t.Context()).quality
			profile := domain.NewRequestProfile("/v1/chat/completions")
			healthy, err := app.repository.GetHealthy(t.Context())
			require.NoError(t, err)
			floor := &qualityFloor{ranking: quality, rule: quality.rules[tt.task], rank: 1, asked: 3}
			endpoints := app.resolveLevelEndpoints(t.Context(), profile, floor, healthy, app.logger)
			listed := slices.Contains(app.listedAliases(t.Context(), "", nil), tt.task)
			assert.Equal(t, tt.status == 0, listed, "a name is listed if it can be used")
			if tt.status != 0 {
				assert.Empty(t, endpoints)
				assert.Equal(t, tt.status, profile.RoutingDecision.StatusCode)
				assert.Error(t, qualityUnavailable(profile.RoutingDecision))
				return
			}
			raw, _ := profile.InspectionMeta.Load(constants.InspectionMetaModelChoiceKey)
			got := map[string][]string{}
			for _, e := range endpoints {
				got[e.Name] = raw.(*domain.ModelChoice).Candidates(e.URLString)
			}
			assert.Equal(t, tt.want, got)
		})
	}
	_, err = config.ParseModelRanking([]byte("ranking: [A]\ntasks: {x: {at_least: A, context: -1}}"))
	require.ErrorContains(t, err, "context")
}
