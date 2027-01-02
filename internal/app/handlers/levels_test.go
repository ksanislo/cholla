package handlers

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const taskRanking = `
ranking: [Huge, [Big, Big-B], [Small, Small-B], Nano]
tasks:
  coding: Big-B
  chat: {at_least: Small, prefer: best}
  strong: {at_least: Big, load_better: true, exclude: [Big-B]}
  lax: {at_least: Huge, degrade: true}
  seeing: {at_least: Big, requires: [vision]}
lacks:
  vision: [Big]
`

func TestTasksOnEveryRoute(t *testing.T) {
	both := func(models ...string) map[string][]string { return map[string][]string{"a": models, "b": models} }
	everything := both("Huge", "Big", "Big-B", "Small", "Nano", "Embed")
	loaded := func(a, b string) map[string][]string { return map[string][]string{"a": {a}, "b": {b}} }
	const image = `[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]`
	anyHost := map[string]domain.ClientCredential{"a": {}, "b": {}}
	orBetter := &domain.Client{Name: "c", OrBetter: true, Keychain: anyHost}

	for _, tt := range []struct {
		name, model, header, want, degraded string
		fleet                               choiceFleet
		status                              int
	}{
		{name: "nothing loaded loads the named model", model: "coding", fleet: choiceFleet{hosts: everything}, want: "a:Big-B"},
		{name: "a loaded equal", model: "coding", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Big")}, want: "b:Big"},
		{name: "an equal where the host lacks it", model: "coding", fleet: choiceFleet{hosts: both("Huge", "Big")}, want: "a:Big"},
		{name: "a loaded better one", model: "coding", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Huge")}, want: "b:Huge"},
		{name: "the nearest of two", model: "coding", fleet: choiceFleet{hosts: everything, loaded: loaded("Huge", "Big")}, want: "b:Big"},
		{name: "the best of two", model: "chat", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Huge")}, want: "b:Huge"},
		{name: "a better one is not loaded", model: "coding", fleet: choiceFleet{hosts: both("Huge")}, status: 503},
		{name: "unless the task says so", model: "strong", fleet: choiceFleet{hosts: both("Huge", "Big-B")}, want: "a:Huge"},
		{name: "never a worse one", model: "coding", fleet: choiceFleet{hosts: both("Small", "Nano"), loaded: loaded("Small", "Nano")}, status: 503},
		{name: "unless the task says so, marked", model: "lax", fleet: choiceFleet{hosts: both("Small", "Big")}, want: "a:Big", degraded: "min=Huge got=Big"},
		{name: "a header asks for more", model: "chat", header: "Big", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Big")}, want: "b:Big"},
		{name: "a header cannot ask for less", model: "coding", header: "nano", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Big")}, want: "b:Big"},
		{name: "min and a model", model: "min:Big-B", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Big")}, want: "b:Big"},
		{name: "an image skips what cannot see", model: "coding", fleet: choiceFleet{hosts: everything, loaded: loaded("Big", "Huge"), content: image}, want: "b:Huge"},
		{name: "text does not", model: "coding", fleet: choiceFleet{hosts: everything, loaded: loaded("Big", "Huge")}, want: "a:Big"},
		{name: "a required ability", model: "seeing", fleet: choiceFleet{hosts: everything, loaded: loaded("Big", "Small")}, want: "a:Big-B"},
		{name: "a real name means itself", model: "Big", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Huge")}, want: "a:Big"},
		{name: "also if better ones may answer, as it can be loaded", model: "Big", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Huge"), client: orBetter}, want: "a:Big"},
		{name: "a name that no host has", model: "Big", fleet: choiceFleet{hosts: both("Huge"), loaded: loaded("Huge", ""), client: orBetter}, status: 404},
		{name: "unranked models still answer", model: "Embed", fleet: choiceFleet{hosts: everything, loaded: loaded("Small", "Huge"), client: orBetter}, want: "a:Embed"},
	} {
		tt.fleet.ranking = taskRanking
		send := tt.fleet.start(t)
		for _, route := range choiceRoutes {
			t.Run(tt.name+"/"+route, func(t *testing.T) {
				headers := map[string]string{}
				if tt.header != "" {
					headers = minQuality(tt.header)
				}
				got := send(t, route, tt.model, headers)
				if tt.status != 0 {
					assert.Equal(t, tt.status == http.StatusNotFound, got.status == http.StatusNotFound, got.body)
					assert.GreaterOrEqual(t, got.status, 400, got.body)
					assert.Empty(t, got.endpoint)
					return
				}
				assert.Equal(t, tt.want, got.endpoint+":"+got.model, got.body)
				assert.Equal(t, tt.degraded, got.headers.Get(constants.HeaderXOllaDegraded))
			})
		}
	}
}

// Who may be given a better model than the one that the request names.
func TestBetterRuleFor(t *testing.T) {
	t.Parallel()
	app := rankedApp(t, "ranking: [Big, Small]\ntasks: {any: Small}\n")
	named := app.naming(t.Context())
	allowed := func(ctx context.Context, name string) bool { return named.betterRuleFor(ctx, name) != nil }
	assert.True(t, allowed(t.Context(), "small"), "everybody, where there are no clients")
	assert.False(t, allowed(t.Context(), "any"), "a task has its own rule")
	assert.False(t, allowed(t.Context(), "Embed"), "nothing is better than an unranked model")
	assert.False(t, allowed(domain.WithViaOlla(t.Context()), "Small"), "the other one has settled it")
	assert.True(t, allowed(domain.WithClient(t.Context(), &domain.Client{OrBetter: true}), "Small"))
	assert.False(t, allowed(domain.WithClient(t.Context(), &domain.Client{}), "Small"))
	named.orBetter = false
	assert.False(t, allowed(t.Context(), "Small"))
}

// While the host with the named model is down, only a better one that is loaded already answers.
func TestResolveNamed_HostDown(t *testing.T) {
	t.Parallel()
	app := rankedApp(t, "ranking: [Big, Small]\ntasks: {any: Small}\n")
	other := &domain.Endpoint{Name: "b", URLString: "http://b", Status: domain.StatusHealthy}
	app.modelRegistry = &fleetRegistry{models: map[string][]string{"http://a": {"Small"}, "http://b": {"Big"}}}
	running := "Big"
	app.modelsOnFn = func(e *domain.Endpoint) []balancer.ModelStatus {
		if e == other && running != "" {
			return []balancer.ModelStatus{{Model: running}}
		}
		return nil
	}
	named := app.naming(t.Context())
	ask := func() []*domain.Endpoint {
		profile := domain.NewRequestProfile("/v1/chat/completions")
		floor := &qualityFloor{ranking: named.quality, rule: named.betterRuleFor(t.Context(), "Small"), rank: 1, asked: 2, named: true}
		return app.resolveNamed(t.Context(), profile, floor, []*domain.Endpoint{other}, func() []*domain.Endpoint { return []*domain.Endpoint{} })
	}
	assert.Equal(t, []*domain.Endpoint{other}, ask())
	running = ""
	assert.Empty(t, ask(), "no load is caused for it, and the client hears that at once")
}

// A host that has just come back may hold the better model, but Olla has not asked what it holds
// yet. The request waits for that answer, as at the start for a host that has not been asked,
// instead of hearing the model is unavailable at once.
func TestResolveNamed_WaitsForHostThatCameBack(t *testing.T) {
	t.Parallel()
	app := rankedApp(t, "ranking: [Big, Small]\ntasks: {any: Small}\n")
	other := &domain.Endpoint{Name: "b", URLString: "http://b", Status: domain.StatusHealthy, LoadedModelsURLString: "http://b/running"}
	app.modelRegistry = &fleetRegistry{models: map[string][]string{"http://a": {"Small"}, "http://b": {"Big"}}}
	asked := make(chan struct{})
	app.modelsOnFn = func(e *domain.Endpoint) []balancer.ModelStatus {
		if e != other {
			return nil
		}
		select {
		case <-asked:
			return []balancer.ModelStatus{{Model: "Big"}}
		default:
			return nil // it has not said what it holds yet
		}
	}
	named := app.naming(t.Context())
	ask := func() []*domain.Endpoint {
		profile := domain.NewRequestProfile("/v1/chat/completions")
		floor := &qualityFloor{ranking: named.quality, rule: named.betterRuleFor(t.Context(), "Small"), rank: 1, asked: 2, named: true}
		return app.resolveNamed(t.Context(), profile, floor, []*domain.Endpoint{other}, func() []*domain.Endpoint { return []*domain.Endpoint{} })
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(asked)
	}()
	assert.Equal(t, []*domain.Endpoint{other}, ask(), "waits for the host to say it holds the better model")
}

func TestWatchRanking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ranking.yaml")
		write := func(content string) {
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		}
		write("ranking: [Big, Small]\ntasks: {coding: Big}\n")
		cfg := config.DefaultConfig()
		cfg.ModelRankingFile, cfg.Proxy.LoadBalancer = path, "priority"
		require.NoError(t, cfg.Validate())

		log := &mockStyledLogger{}
		app := &Application{Config: cfg, logger: log, StartTime: time.Now(), modelRegistry: &fleetRegistry{
			models: map[string][]string{"http://a": {"Big", "Small", "Other"}, "http://p": {"Big", "talk", "Theirs"}},
		}}
		app.repository = &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint {
			return []*domain.Endpoint{{Name: "a", URLString: "http://a"}, {Name: "p", URLString: "http://p", Peer: true}}
		}}
		app.liveNaming.Store(newModelNaming(cfg, cfg.Ranking(), log))
		var useOf func(string) domain.NameUse
		app.WatchOwnNames(func(use func(string) domain.NameUse) { useOf = use })
		var changes []*config.ModelRanking
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			app.WatchRanking(ctx, func(r *config.ModelRanking) { changes = append(changes, r) })
		}()
		settle := func() RankingStatus {
			time.Sleep(3 * rankingPollInterval)
			synctest.Wait()
			return *app.rankingStatus.Load()
		}
		task := func(name string) string {
			if rule := app.naming(t.Context()).levelRuleFor(name); rule != nil {
				return rule.Models[0]
			}
			return ""
		}

		status := settle()
		assert.Empty(t, changes, "nothing has changed yet")
		assert.Empty(t, status.Error)
		started := app.naming(t.Context())

		write("ranking: [Big, Small, Gone]\ntasks: {coding: Small, talk: Big}\n")
		status = settle()
		assert.Equal(t, "Small", task("coding"))
		assert.Equal(t, "Big", task("talk"), "a peer has that name too")
		assert.Empty(t, status.ShadowedModels)
		assert.Equal(t, domain.NameDefined, useOf("talk"), "whoever decides about a peer's names hears of the change")
		assert.Equal(t, []string{"Gone"}, status.MissingModels)
		assert.Equal(t, map[string]string{"coding": "Small", "talk": "Big"}, status.Tasks)
		assert.Len(t, changes, 1)
		assert.Equal(t, []string{"Big"}, started.quality.rules["coding"].Models, "a request keeps what it started with")

		write("ranking: [Big, Small, Gone]\ntasks: {coding: {at_least: Small, aliases: ['old/name:7b'], prefer_hosts: [far]}, talk: Big}\n")
		status = settle()
		assert.Equal(t, "Small", task("old/name:7b"))
		assert.Equal(t, []string{"far"}, status.UnknownHosts, "a warning, since another Olla may have it")
		assert.Empty(t, status.Error)
		write("ranking: [Big, Small, Gone]\ntasks: {coding: Small, talk: Big}\n")
		settle()
		assert.Empty(t, task("old/name:7b"))
		changes = changes[:1]

		for name, broken := range map[string]string{
			"unranked":     "ranking: [Big]\ntasks: {coding: Small}\n",
			"unreadable":   "ranking: [Big",
			"empty":        "",
			"a real model": "ranking: [Big]\ntasks: {Other: Big}\n",
		} {
			write(broken)
			status = settle()
			assert.NotEmpty(t, status.Error, name)
			assert.Equal(t, "Small", task("coding"), name)
		}
		require.NoError(t, os.Remove(path))
		status = settle()
		assert.Contains(t, status.Error, "no such file")
		assert.Equal(t, "Small", task("coding"))
		assert.Len(t, changes, 1)

		write("ranking: [Big, Small, Gone]\ntasks: {coding: Small, talk: Big}\n")
		status = settle()
		assert.Empty(t, status.Error, "the good file is back")
		assert.Len(t, changes, 1)
		cancel()
		<-done
	})
}

// What a peer calls its models and tasks never changes what a name means here.
func TestOwnNames(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ModelAliases = map[string][]string{"fast": {"Small"}, "Mid": {"mid", "mid-mlx"}, "far-task": {"theirs"}}
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big, Small]\ntasks: {coding: {at_least: Big, aliases: [code, 'old-*']}}\n"))
	require.NoError(t, err)
	log := &mockStyledLogger{}
	ranked, plain := newModelNaming(cfg, ranking, log), newModelNaming(cfg, nil, log)
	for _, tt := range []struct {
		name          string
		ranked, plain domain.NameUse // with a ranking and without
	}{
		{"coding", domain.NameDefined, domain.NameUnused},
		{"Code", domain.NameDefined, domain.NameUnused},
		{"old-thing", domain.NamePattern, domain.NameUnused},
		{"big:latest", domain.NameRanked, domain.NameUnused},
		{"min:big", domain.NameDefined, domain.NameUnused},
		{"min:theirs", domain.NameDefined, domain.NameUnused},
		{"fast", domain.NameDefined, domain.NameDefined},
		{"mid", domain.NameListed, domain.NameListed},
		{"far-task", domain.NameDefined, domain.NameDefined},
		{"theirs", domain.NameUnused, domain.NameUnused},
	} {
		assert.Equal(t, []domain.NameUse{tt.ranked, tt.plain}, []domain.NameUse{ranked.useOf(tt.name), plain.useOf(tt.name)}, tt.name)
	}
}

// A new ranking does not take a model away from a conversation that is using it.
func TestRankingChangeSparesConversations(t *testing.T) {
	ranking := func(content string) *qualityRanking {
		r, err := config.ParseModelRanking([]byte(content))
		require.NoError(t, err)
		return newQualityRanking(r, config.QualityConfig{})
	}
	host := &domain.Endpoint{Name: "a", URLString: "http://a", Status: domain.StatusHealthy, LoadedModelsURLString: "http://a/running"}
	app := &Application{modelRegistry: &fleetRegistry{models: map[string][]string{"http://a": {"Big", "Small"}}}}
	now := ranking("ranking: [Big, Small]\ntasks: {coding: Big}\nlacks: {vision: [Small]}\n")
	for name, tt := range map[string]struct {
		floor qualityFloor
		want  []string
	}{
		"new chat":          {floor: qualityFloor{asked: 2}, want: []string{"Big"}},
		"running chat":      {floor: qualityFloor{asked: 2, kept: "Small"}, want: []string{"Big", "Small"}},
		"asks for more":     {floor: qualityFloor{asked: 0, kept: "Small"}, want: []string{"Big"}},
		"sends an image":    {floor: qualityFloor{asked: 2, kept: "Small", needs: []string{config.NeedVision}}, want: []string{"Big"}},
		"model is unlisted": {floor: qualityFloor{asked: 2, kept: "Gone"}, want: []string{"Big"}},
	} {
		t.Run(name, func(t *testing.T) {
			tt.floor.ranking, tt.floor.rule = now, now.rules["coding"]
			profile := domain.NewRequestProfile("/v1/chat/completions")
			endpoints := app.resolveLevelEndpoints(t.Context(), profile, &tt.floor, []*domain.Endpoint{host}, &mockStyledLogger{})
			require.Len(t, endpoints, 1)
			raw, _ := profile.InspectionMeta.Load(constants.InspectionMetaModelChoiceKey)
			assert.Equal(t, tt.want, raw.(*domain.ModelChoice).Candidates("http://a"))
			assert.Equal(t, 1, len(now.rules["coding"].Level), "the shared rule must not change")
		})
	}
}

func TestLoadedModelStatus(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big, Small]"))
	require.NoError(t, err)
	app := &Application{quality: newQualityRanking(ranking, config.QualityConfig{})}
	app.SetModelsOnFn(func(*domain.Endpoint) []balancer.ModelStatus {
		return []balancer.ModelStatus{{Model: "small", Tier: 1, Ranked: true, Downgradable: true}, {Model: "embed"}}
	})
	got := app.loadedModelStatus(t.Context(), &domain.Endpoint{})
	assert.Equal(t, []domain.LoadedModelStatus{{Model: "small", Tier: "Small", Downgradable: true}, {Model: "embed"}}, got)
	assert.Empty(t, app.loadedModelStatus(domain.WithClient(t.Context(), &domain.Client{}), &domain.Endpoint{}))
}
