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
