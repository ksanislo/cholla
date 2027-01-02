package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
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

func (r *hostsRepository) GetAll(context.Context) ([]*domain.Endpoint, error) { return r.hosts, nil }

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
		"something-else": -1,
		"coding-384":     393216, "Code-384": 393216, "CODE-384": 393216, "coding-2048": 2097152, "default-7": 7168, "chat-7": -1,
		"coding-0": -1, "coding-0384": -1, "coding-": -1, "coding--384": -1, "coding-+384": -1, "coding-384k": -1, "coding- 384": -1,
		"coding-99999": 99999 << 10, "coding-100000": -1, "coding-20270101": -1, "coding-9223372036854775807": -1, "coding-36893488147419103616": -1,
		"coding-256-384": -1, "coding-384-384": -1, "deep-256-384": -1, "-384": -1, "384": -1, "nothing-384": -1, "CODE-1024-384": -1,
	} {
		assert.Equal(t, want, context(name), name)
	}
	rule := app.naming(t.Context()).levelRuleFor("Code-256")
	assert.Equal(t, "coding", rule.Task.Name, "counted with the task")
	assert.Equal(t, []any{4, int64(262144)}, []any{*rule.Task.Rank, rule.Task.Context})
	assert.Equal(t, []string{"Big", "Best"}, rule.Models)

	listed := app.listedAliases(t.Context(), "", nil)
	assert.Subset(t, listed, []string{"coding", "coding-256", "Code-512", "default-256"})
	assert.NotContains(t, listed, "coding-1024", "no host has the room")
	assert.NotContains(t, listed, "coding-384", "any number will do, so they cannot all be listed")
	assert.Equal(t, domain.NameDefined, app.naming(t.Context()).useOf("coding-384"))
	assert.Equal(t, domain.NameUnused, app.naming(t.Context()).useOf("nothing-384"))

	has.models["http://a"] = append(has.models["http://a"], "coding-256")
	assert.Equal(t, int64(-1), context("coding-256"), "a real model comes first")
	assert.Equal(t, int64(262144), context("Code-256"))
	assert.NotContains(t, app.listedAliases(t.Context(), "", nil), "coding-256", "it is in the list as a model")
	assert.True(t, app.naming(t.Context()).resolver.IsAlias("coding-384"))
	has.models["http://a"] = append(has.models["http://a"], "coding-384")
	assert.Equal(t, int64(-1), context("coding-384"), "the same for any other size")
	assert.False(t, app.naming(t.Context()).resolver.IsAlias("coding-384"))

	cfg.DefaultModel = "Code-384"
	app.renameModels(nil)
	assert.Equal(t, int64(393216), context("default"))
	assert.Equal(t, "Code-384", app.naming(t.Context()).fallback)
}

// One line in the ranking is enough for a task of every size, and all of them follow it.
func TestSizesFollowTheirTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ranking.yaml")
		write := func(content string) { require.NoError(t, os.WriteFile(path, []byte(content), 0o600)) }
		write("ranking: [Big, Small]\ntasks: {coding: Big}\n")
		var notes [][]any
		cfg, log := config.DefaultConfig(), &notingLogger{notes: &notes}
		cfg.ModelRankingFile = path
		require.NoError(t, cfg.Validate())
		app := &Application{Config: cfg, logger: log, StartTime: time.Now(), modelRegistry: &fleetRegistry{}}
		app.liveNaming.Store(newModelNaming(cfg, cfg.Ranking(), log))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			app.WatchRanking(ctx, func(*config.ModelRanking) {})
		}()
		defer func() { cancel(); <-done }()
		settle := func() {
			time.Sleep(3 * rankingPollInterval)
			synctest.Wait()
		}
		check := func(models ...string) {
			t.Helper()
			named := app.naming(t.Context())
			base := named.levelRuleFor("coding")
			assert.Equal(t, models, base.Models)
			for name, tokens := range map[string]int64{"coding-256": 262144, "coding-384": 393216, "coding-512": 524288} {
				rule := named.levelRuleFor(name)
				require.NotNil(t, rule, name)
				assert.Equal(t, tokens, rule.Context)
				assert.Equal(t, base, rule.WithContext(0), "nothing but the size differs")
				assert.Equal(t, models, named.modelsNamed(name))
			}
		}
		settle()
		check("Big")
		assert.Empty(t, notes)
		write("ranking: [Big, Small]\ntasks: {coding: Small}\n")
		settle()
		check("Small", "Big")

		write("ranking: [Big, Small]\ntasks: {coding: Small, other-512: Big, coding-384: {at_least: Big, context: 1000, aliases: [Coding-512]}}\n")
		settle()
		settle()
		assert.Equal(t, [][]any{{"names", []string{"Coding-512", "coding-384"}}}, notes, "said once")
		named := app.naming(t.Context())
		assert.Equal(t, []any{[]string{"Big"}, int64(1000)}, []any{named.levelRuleFor("coding-384").Models, named.levelRuleFor("coding-384").Context}, "its own line counts")
	})
}

type notingLogger struct {
	notes *[][]any
	mockStyledLogger
}

func (l *notingLogger) Info(msg string, args ...any) {
	if strings.Contains(msg, "beside their task") {
		*l.notes = append(*l.notes, args)
	}
}

type lastSelector struct{}

func (lastSelector) Select(_ context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	return endpoints[len(endpoints)-1], nil
}
func (lastSelector) Name() string                            { return "last" }
func (lastSelector) IncrementConnections(_ *domain.Endpoint) {}
func (lastSelector) DecrementConnections(_ *domain.Endpoint) {}

// A chat that asks for more room stays on its host, if that has it.
func TestChatKeepsItsHostWhenItsSizeChanges(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big]\ntasks: {coding: {at_least: Big, aliases: [Code]}, coding-640: Big}\n"))
	require.NoError(t, err)
	host := func(name string, tokens int64) *domain.Endpoint {
		e := &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
		e.Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: map[string]int64{"big": tokens}})
		return e
	}
	small, home, other := host("small", 256<<10), host("home", 600<<10), host("other", 2048<<10)
	hosts := []*domain.Endpoint{small, home}
	cfg := config.DefaultConfig()
	app := &Application{
		Config: cfg, logger: &mockStyledLogger{}, repository: &hostsRepository{hosts: []*domain.Endpoint{small, home, other}},
		modelRegistry: &fleetRegistry{models: map[string][]string{"http://small": {"Big"}, "http://home": {"Big"}, "http://other": {"Big"}}},
	}
	app.liveNaming.Store(newModelNaming(cfg, ranking, app.logger))
	sticky := balancer.NewStickySessionWrapper(lastSelector{}, cfg.Proxy.StickySessions)
	sticky.Start()
	defer sticky.Stop()
	turns := `{"role":"user","content":"a"}`
	ask := func(name string) string {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[`+turns+`]}`))
		turns += `,{"role":"assistant","content":"b"},{"role":"user","content":"c"}`
		pr := &proxyRequest{model: name, method: http.MethodPost, targetPath: "/v1/chat/completions", stats: &ports.RequestStats{}, profile: domain.NewRequestProfile("/v1/chat/completions")}
		require.NoError(t, app.readQualityFloor(r, pr))
		usable := app.resolveLevelEndpoints(t.Context(), pr.profile, qualityFloorOf(pr.profile), hosts, app.logger)
		require.NotEmpty(t, usable, name)
		ctx, _, _ := app.injectStickyKey(t.Context(), r, app.stickyModelName(t.Context(), name))
		chosen, err := sticky.Select(ctx, usable)
		require.NoError(t, err)
		return chosen.Name
	}
	assert.Equal(t, "home", ask("coding-256"))
	hosts = append(hosts, other) // where a new chat goes
	for _, name := range []string{"coding-512", "coding-384", "coding", "CODING-300", "coding-256"} {
		assert.Equal(t, "home", ask(name), name)
	}
	assert.Equal(t, "other", ask("coding-1024"), "it has to move where there is no room")
	assert.Equal(t, "other", ask("coding-256"), "and is not sent back")

	for name, want := range map[string]string{"coding-640": "coding-640", "Code-384": "Code", "code-256": "Code", "coding-256": "coding"} {
		assert.Equal(t, want, app.stickyModelName(t.Context(), name), "one that is written is a task of its own")
	}
}

// The answer says what would be possible, but not what others have.
func TestLargestContextInTheError(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big, Small]\ntasks: {coding: Small}\n"))
	require.NoError(t, err)
	host := func(name string, contexts map[string]int64) *domain.Endpoint {
		e := &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, LoadedModelsURLString: "http://" + name, Availability: domain.NewAvailability(nil, false, 0)}
		e.Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: contexts})
		return e
	}
	a, secret := host("a", map[string]int64{"small": 256 << 10, "big": 384 << 10}), host("secret", map[string]int64{"small": 1024 << 10})
	app := &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{}, repository: &hostsRepository{hosts: []*domain.Endpoint{a, secret}},
		modelRegistry: &fleetRegistry{models: map[string][]string{"http://a": {"Big", "Small"}, "http://secret": {"Small"}}},
	}
	app.liveNaming.Store(newModelNaming(app.Config, ranking, app.logger))
	ask := func(ctx context.Context, name string) *domain.ModelRoutingDecision {
		quality := app.naming(ctx).quality
		profile := domain.NewRequestProfile("/v1/chat/completions")
		floor := &qualityFloor{ranking: quality, rule: app.naming(ctx).levelRuleFor(name), rank: 1, asked: 2}
		healthy, err := app.repository.GetHealthy(ctx)
		require.NoError(t, err)
		app.resolveLevelEndpoints(ctx, profile, floor, usableEndpoints(ctx, healthy), app.logger)
		return profile.RoutingDecision
	}
	assert.EqualError(t, qualityUnavailable(ask(t.Context(), "coding-2000")),
		"no endpoint can give this model name the context size it stands for, the largest is 1024 (1048576 tokens)")
	limited := domain.WithClient(t.Context(), &domain.Client{Name: "guest", Keychain: map[string]domain.ClientCredential{"a": {}}})
	decision := ask(limited, "coding-512")
	assert.Equal(t, http.StatusNotFound, decision.StatusCode)
	assert.EqualError(t, qualityUnavailable(decision),
		"no endpoint can give this model name the context size it stands for, the largest is 384 (393216 tokens)")

	secret.Status = domain.StatusOffline
	decision = ask(t.Context(), "coding-512")
	assert.Equal(t, http.StatusServiceUnavailable, decision.StatusCode, "the host with the room is only away")
	assert.NotContains(t, qualityUnavailable(decision).Error(), "largest")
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
