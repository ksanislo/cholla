package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestModelCatalogue(t *testing.T) {
	const big, small, fast = "Qwen9-35B-A3B-UD-Q4_K_XL", "Gem-8B-Q8_0", "fast"
	list := func(names ...string) *domain.EndpointModels {
		models := &domain.EndpointModels{}
		for _, name := range names {
			models.Models = append(models.Models, &domain.ModelInfo{Name: name})
		}
		return models
	}
	host := func(name string, status domain.EndpointStatus, onlyWhenLoaded bool) *domain.Endpoint {
		return &domain.Endpoint{Name: name, URLString: "http://" + name, Status: status, Availability: domain.NewAvailability(nil, onlyWhenLoaded, 0)}
	}
	current, picky, older := host("current", domain.StatusHealthy, false), host("picky", domain.StatusHealthy, true), host("older", domain.StatusHealthy, false)
	filtered, away, silent, peer := host("filtered", domain.StatusHealthy, false), host("away", domain.StatusOffline, false), host("silent", domain.StatusOffline, false), host("peer", domain.StatusHealthy, false)
	for _, saguaro := range []*domain.Endpoint{current, picky, older, silent} {
		saguaro.LoadedModelsFormat = domain.LoadedModelsSaguaro
	}
	current.Availability.SetInstalled([]domain.InstalledModel{
		{Name: big, Loaded: true, Aliases: []string{fast}, Size: 21_000_000_000}, {Name: small, Quant: "Q8_0", Params: "8B"},
	})
	picky.Availability.SetInstalled([]domain.InstalledModel{{Name: small, Loaded: true}, {Name: big}})
	filtered.ModelFilter = &domain.FilterConfig{Include: []string{"Q*", "old-*"}, Exclude: []string{"*-uncut"}}
	filtered.Availability.SetKeptAway([]*domain.ModelInfo{{Name: "Qwen1-uncut", Size: 5_000_000_000}, {Name: small}})
	peer.Peer = true
	peer.Availability.SetTaskNames([]string{"coding"})

	ranking, err := config.ParseModelRanking([]byte("ranking: [fast, " + small + ", nowhere-70B-Q2_K]\ntasks: {coding: fast, any: nowhere-70B-Q2_K}"))
	require.NoError(t, err)
	log := &mockStyledLogger{}
	cfg := config.DefaultConfig()
	cfg.Clients = []config.ClientConfig{
		{Name: "voice", Key: "secret-of-voice", Keychain: map[string]config.KeychainEntry{"current": {Key: "secret-at-current"}, "peer": {}}},
		{Name: "agents", Keychain: map[string]config.KeychainEntry{"current": {}}},
	}
	endpoints := []*domain.Endpoint{peer, silent, away, filtered, older, picky, current}
	app := &Application{
		Config: cfg, logger: log,
		repository: &mockEndpointRepository{getEndpointsFunc: func() []*domain.Endpoint { return endpoints }},
		modelRegistry: &extrasRegistry{models: map[string]*domain.EndpointModels{
			current.URLString: list(big, small, fast), picky.URLString: list(small, big), older.URLString: list(big),
			filtered.URLString: list("old-thing"), away.URLString: list("old-thing"),
			// Written differently, by an alias that only a host here explains, and a task.
			peer.URLString: list("gem-8b-q8_0", fast, "coding"),
		}},
	}
	app.liveNaming.Store(newModelNaming(app.Config, ranking, log))
	app.SetModelsOnFn(func(e *domain.Endpoint) []balancer.ModelStatus {
		return map[*domain.Endpoint][]balancer.ModelStatus{current: {{Model: big}}, picky: {{Model: small}}, older: {{Model: big}}}[e]
	})
	app.SetRoomForFn(func(e *domain.Endpoint, model string) domain.ModelRoom {
		switch {
		case e == peer && model == fast:
			return domain.ModelRoom{Loaded: new(true), Free: new(int64(7))}
		case e == peer:
			return domain.ModelRoom{Loaded: new(false), Free: new(int64(0))}
		case e == current:
			return domain.ModelRoom{Free: new(int64(3))}
		}
		return domain.ModelRoom{}
	})

	get := func(client *domain.Client) (*ModelCatalogue, map[string]map[string]ModelMark, string) {
		r := httptest.NewRequest(http.MethodGet, "/internal/status/models?catalogue=true", nil)
		if client != nil {
			r = r.WithContext(domain.WithClient(r.Context(), client))
		}
		w := httptest.NewRecorder()
		app.modelsStatusHandler(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		var got ModelStatusResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotNil(t, got.Catalogue)
		marks := map[string]map[string]ModelMark{}
		for _, model := range got.Catalogue.Models {
			require.Len(t, model.Marks, len(got.Catalogue.Hosts))
			marks[model.Name] = map[string]ModelMark{}
			for i, mark := range model.Marks {
				marks[model.Name][got.Catalogue.Hosts[i].Name] = mark
			}
		}
		return got.Catalogue, marks, w.Body.String()
	}
	names := func(c *ModelCatalogue) (hosts, models []string) {
		for _, h := range c.Hosts {
			hosts = append(hosts, h.Name)
		}
		for i := range c.Models {
			models = append(models, c.Models[i].Name)
		}
		return hosts, models
	}

	catalogue, marks, body := get(nil)
	hosts, models := names(catalogue)
	assert.Equal(t, []string{"away", "current", "filtered", "older", "picky", "silent", "peer"}, hosts)
	assert.Equal(t, []string{big, small, "nowhere-70B-Q2_K", "old-thing", "Qwen1-uncut"}, models, "by level, and no alias or task")
	free := new(int64(3))
	assert.Equal(t, map[string]ModelMark{
		"current": {State: modelLoaded, Free: free}, "picky": {State: modelInstalled, KeptAway: keptUntilLoaded}, "older": {State: modelLoaded},
		"filtered": {State: modelAbsent}, "away": {State: modelAbsent}, "silent": {State: modelUnknown}, "peer": {State: modelLoaded, Free: new(int64(7))},
	}, marks[big])
	assert.Equal(t, map[string]ModelMark{
		"current": {State: modelInstalled}, "picky": {State: modelLoaded}, "older": {State: modelUnknown},
		"filtered": {State: modelAvailable, KeptAway: keptByFilter, Rule: "include: Q*, old-*"}, "away": {State: modelAbsent}, "silent": {State: modelUnknown},
		"peer": {State: modelInstalled},
	}, marks[small])
	assert.Equal(t, ModelMark{State: modelAvailable, KeptAway: keptByFilter, Rule: "exclude: *-uncut"}, marks["Qwen1-uncut"]["filtered"])
	assert.Equal(t, modelOffline, marks["old-thing"]["away"].State)
	assert.Equal(t, modelAvailable, marks["old-thing"]["filtered"].State)
	for name, mark := range marks["nowhere-70B-Q2_K"] {
		assert.Contains(t, []string{modelAbsent, modelUnknown}, mark.State, name)
	}

	first, last := catalogue.Models[0], catalogue.Models[2]
	assert.Equal(t, 1, first.Level, "ranked by its alias")
	assert.Equal(t, []string{"any", "coding"}, first.Tasks)
	assert.Equal(t, []string{fast}, first.Aliases)
	assert.Equal(t, "19.56 GB", first.Size)
	assert.Equal(t, []any{3, "70B", "Q2_K", []string{"any"}}, []any{last.Level, last.Params, last.Quant, last.Tasks})
	assert.Equal(t, []string{"family", "params", "quant"}, last.Guessed)
	assert.Equal(t, "4.66 GB", catalogue.Models[4].Size, "also of a model that is kept away")

	byName := map[string]CatalogueHost{}
	for _, h := range catalogue.Hosts {
		byName[h.Name] = h
	}
	assert.Equal(t, []string{listsInstalled, listsLoaded, listsOffered, ""}, []string{byName["current"].Lists, byName["older"].Lists, byName["peer"].Lists, byName["silent"].Lists})
	assert.Equal(t, []string{"agents", "voice"}, byName["current"].Clients)
	assert.Equal(t, []string{"voice"}, byName["peer"].Clients)
	assert.Equal(t, []bool{true, false}, []bool{byName["current"].AllClients, byName["peer"].AllClients})
	everywhere := *cfg
	everywhere.Clients = append(slices.Clone(cfg.Clients), config.ClientConfig{Name: "tools", Hosts: config.AllHosts, Keychain: map[string]config.KeychainEntry{"picky": {Excluded: true}}})
	may := func(endpoint *domain.Endpoint) CatalogueHost {
		changed := &Application{Config: &everywhere}
		return changed.catalogueHost(t.Context(), &catalogueEntry{endpoint: endpoint}, nil, true)
	}
	assert.Equal(t, []string{"tools"}, may(silent).Clients)
	assert.Equal(t, []string{"tools", "voice"}, may(peer).Clients)
	assert.Empty(t, may(picky).Clients)
	assert.True(t, may(current).AllClients)
	assert.Contains(t, body, `"clients":[]`, "nobody may use it, which is not the same as no keys")
	assert.NotContains(t, body, "secret")
	assert.Equal(t, filtered.ModelFilter, byName["filtered"].ModelFilter)

	catalogue, marks, body = get(&domain.Client{Name: "agents", Keychain: map[string]domain.ClientCredential{"filtered": {}, "older": {}}})
	hosts, models = names(catalogue)
	assert.Equal(t, []string{"filtered", "older"}, hosts)
	assert.Equal(t, []string{"old-thing", big}, models, "nothing that it cannot use, and no ranking")
	assert.Equal(t, modelLoaded, marks[big]["older"].State)
	for _, secret := range []string{"voice", "include", "uncut", "nowhere", "current", "picky", `"level"`, `"tasks"`, `"clients"`} {
		assert.NotContains(t, body, secret)
	}

	// Without the question nothing is added.
	w := httptest.NewRecorder()
	app.modelsStatusHandler(w, httptest.NewRequest(http.MethodGet, "/internal/status/models", nil))
	assert.NotContains(t, w.Body.String(), "catalogue")
}

func TestModelCatalogue_LoadsAndHolds(t *testing.T) {
	held := []domain.Hold{{Note: "maintenance"}}
	hold := &domain.Endpoint{Name: "hold", URLString: "http://hold", Status: domain.StatusHealthy, Availability: domain.NewAvailability(func() []domain.Hold { return held }, false, 0)}
	busy := &domain.Endpoint{Name: "busy", URLString: "http://busy", Status: domain.StatusOffline, LoadedModelsFormat: domain.LoadedModelsSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	busy.Availability.SetBackend(domain.BackendState{At: time.Now(), Paused: "loading", Coming: "new-one"})
	app := &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{},
		modelsOnFn: func(*domain.Endpoint) []balancer.ModelStatus { return []balancer.ModelStatus{{Model: "m"}} },
		roomForFn:  func(*domain.Endpoint, string) domain.ModelRoom { return domain.ModelRoom{Free: new(int64(2))} },
	}
	app.liveNaming.Store(&modelNaming{})
	listed := map[string]*domain.EndpointModels{hold.URLString: {Models: []*domain.ModelInfo{{Name: "m"}}}}
	catalogue := app.modelCatalogue(t.Context(), listed, []*domain.Endpoint{hold, busy}, nil, nil)
	require.Len(t, catalogue.Models, 2)
	assert.Equal(t, "held", catalogue.Hosts[1].Paused)
	assert.Nil(t, catalogue.Hosts[1].Clients, "no keys are needed")
	assert.Equal(t, []ModelMark{{State: modelUnknown}, {State: modelLoaded}}, catalogue.Models[0].Marks, "no place is free on a host that is held")
	assert.Equal(t, "new-one", catalogue.Models[1].Name)
	assert.Equal(t, []ModelMark{{State: modelLoading}, {State: modelAbsent}}, catalogue.Models[1].Marks)

	response := ModelStatusResponse{Catalogue: catalogue}
	before := hashModelStatusResponse(&response)
	catalogue.Models[0].Marks[1].Free = new(int64(1))
	assert.NotEqual(t, before, hashModelStatusResponse(&response), "the page must see it")
}

// What model_filter keeps away is a secret from clients, whatever name leads to it.
func TestModelCatalogue_FilteredNames(t *testing.T) {
	list := func(names ...string) *domain.EndpointModels {
		models := &domain.EndpointModels{}
		for _, name := range names {
			models.Models = append(models.Models, &domain.ModelInfo{Name: name})
		}
		return models
	}
	host := func(name string, installed ...domain.InstalledModel) *domain.Endpoint {
		e := &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
		e.Availability.SetInstalled(installed)
		return e
	}
	for _, tt := range []struct {
		name string
		// filtering has these models, and its filter lets only the listed names through.
		installed []domain.InstalledModel
		listed    []string
		away      []string
		// other lists these, on a host without a filter.
		other []string
		want  map[string]string // the client's rows: state at "filtering", then the aliases
	}{
		{
			"an alias", []domain.InstalledModel{{Name: "plain", Aliases: []string{"internal-project", "nick"}}}, []string{"plain", "nick"},
			[]string{"Internal-Project"}, []string{"plain"}, map[string]string{"plain": "installed nick"},
		},
		{
			"the model, and not its alias", []domain.InstalledModel{{Name: "internal-x", Aliases: []string{"open"}}}, []string{"open"},
			[]string{"internal-x"}, []string{"other"}, map[string]string{"open": "installed ", "other": "absent "},
		},
		{
			"a model that another host has", []domain.InstalledModel{{Name: "shared", Aliases: []string{"telltale"}}, {Name: "plain"}}, []string{"plain"},
			[]string{"shared", "telltale"}, []string{"shared"}, map[string]string{"plain": "installed ", "shared": "absent "},
		},
		{
			"an alias that is another host's model", []domain.InstalledModel{{Name: "plain", Aliases: []string{"shared"}}}, []string{"plain"},
			[]string{"shared"}, []string{"shared"}, map[string]string{"plain": "installed ", "shared": "absent "},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filtering, other := host("filtering", tt.installed...), host("other")
			filtering.ModelFilter = &domain.FilterConfig{Exclude: []string{"-"}}
			filtering.Availability.SetKeptAway(list(tt.away...).Models)
			app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}}
			app.liveNaming.Store(&modelNaming{})
			client := &domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"filtering": {}, "other": {}}}
			catalogue := app.modelCatalogue(domain.WithClient(t.Context(), client), map[string]*domain.EndpointModels{
				filtering.URLString: list(tt.listed...), other.URLString: list(tt.other...),
			}, []*domain.Endpoint{filtering, other}, nil, nil)
			got := map[string]string{}
			for _, model := range catalogue.Models {
				got[model.Name] = model.Marks[0].State + " " + strings.Join(model.Aliases, " ")
				assert.Empty(t, model.Marks[0].KeptAway)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, listsInstalled, catalogue.Hosts[0].Lists)
		})
	}
	t.Run("everything", func(t *testing.T) {
		filtering := &domain.Endpoint{Name: "filtering", URLString: "http://filtering", Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
		filtering.Availability.SetKeptAway(list("internal-x").Models)
		app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}}
		app.liveNaming.Store(&modelNaming{})
		client := &domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"filtering": {}}}
		hosts := app.modelCatalogue(domain.WithClient(t.Context(), client), nil, []*domain.Endpoint{filtering}, nil, nil).Hosts
		assert.Empty(t, hosts[0].Lists, "as of a host that lists nothing")
		assert.Equal(t, listsInstalled, app.modelCatalogue(t.Context(), nil, []*domain.Endpoint{filtering}, nil, nil).Hosts[0].Lists)
	})
}

// The page asks every few seconds, so that eight times the models may not take 64 times as long.
func TestModelCatalogue_CostGrowsWithTheModels(t *testing.T) {
	cost := func(models int) time.Duration {
		installed, listed := make([]domain.InstalledModel, models), &domain.EndpointModels{}
		for i := range installed {
			name := fmt.Sprintf("model-%d", i)
			installed[i] = domain.InstalledModel{Name: name, Aliases: []string{"alias-" + name}}
			listed.Models = append(listed.Models, &domain.ModelInfo{Name: name}, &domain.ModelInfo{Name: "alias-" + name})
		}
		modelMap := map[string]*domain.EndpointModels{}
		var endpoints []*domain.Endpoint
		for _, name := range []string{"a", "b", "c", "d"} {
			e := &domain.Endpoint{Name: name, URLString: "http://" + name, Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
			e.Availability.SetInstalled(installed)
			endpoints, modelMap[e.URLString] = append(endpoints, e), listed
		}
		app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}}
		app.liveNaming.Store(&modelNaming{})
		best := time.Hour
		for range 5 { // the quickest is the one that nothing else on the machine held up
			start := time.Now()
			require.Len(t, app.modelCatalogue(t.Context(), modelMap, endpoints, nil, nil).Models, models)
			best = min(best, time.Since(start))
		}
		return best
	}
	small, large := cost(250), cost(2000)
	t.Logf("%v for 250 models, %v for 2000", small, large)
	assert.Less(t, large, 24*small)
}

// Names of a peer that mean something else here are not asked for there, and the page says so.
func TestModelCatalogue_NamesLeftOut(t *testing.T) {
	info := func(names ...string) *domain.EndpointModels {
		models := &domain.EndpointModels{}
		for _, name := range names {
			models.Models = append(models.Models, &domain.ModelInfo{Name: name})
		}
		return models
	}
	own := &domain.Endpoint{Name: "own", URLString: "http://own", Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
	peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Status: domain.StatusHealthy, Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	peer.Availability.SetTaskNames([]string{"long-name", "their-task"})
	peer.Availability.SetLeftOut([]*domain.ModelInfo{{Name: "claude-x"}, {Name: "shared"}, {Name: "long-name", NameOnly: true}, {Name: "their-task", NameOnly: true}})
	app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}}
	app.liveNaming.Store(&modelNaming{})
	marks := func(ctx context.Context) map[string]ModelMark {
		listed := map[string]*domain.EndpointModels{own.URLString: info("long-name", "shared", "small"), peer.URLString: info("plain")}
		got := map[string]ModelMark{}
		for _, model := range app.modelCatalogue(ctx, listed, []*domain.Endpoint{own, peer}, nil, nil).Models {
			got[model.Name] = model.Marks[1]
		}
		return got
	}
	assert.Equal(t, map[string]ModelMark{
		"claude-x": {State: modelAvailable, KeptAway: keptByName}, "shared": {State: modelAvailable, KeptAway: keptByName},
		"long-name": {State: modelUnknown, KeptAway: keptByName}, "small": {State: modelAbsent}, "plain": {State: modelAvailable},
	}, marks(t.Context()))
	client := &domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"own": {}, "peer": {}}}
	assert.Equal(t, map[string]ModelMark{
		"shared": {State: modelAbsent}, "long-name": {State: modelAbsent}, "small": {State: modelAbsent}, "plain": {State: modelAvailable},
	}, marks(domain.WithClient(t.Context(), client)), "a client learns no name that it cannot use, nor why")
}

// An older Saguaro names its model also while that is unloaded or the host is held.
func TestModelCatalogue_OlderSaguaro(t *testing.T) {
	host := &domain.Endpoint{
		Name: "old", URLString: "http://old", Status: domain.StatusHealthy, LoadedModelsFormat: domain.LoadedModelsSaguaro,
		Availability: domain.NewAvailability(nil, false, 0),
	}
	loaded := []balancer.ModelStatus{}
	app := &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}, modelsOnFn: func(*domain.Endpoint) []balancer.ModelStatus { return loaded }}
	app.liveNaming.Store(&modelNaming{})
	listed := map[string]*domain.EndpointModels{host.URLString: {Models: []*domain.ModelInfo{{Name: "m"}}}}
	see := func() (CatalogueHost, []ModelMark) {
		catalogue := app.modelCatalogue(t.Context(), listed, []*domain.Endpoint{host}, nil, nil)
		require.Len(t, catalogue.Models, 1)
		return catalogue.Hosts[0], catalogue.Models[0].Marks
	}
	on, marks := see()
	assert.Equal(t, []ModelMark{{State: modelInstalled}}, marks, "known, and not loaded")
	assert.Equal(t, listsLoaded, on.Lists, "it may have others that it does not name")

	host.Availability = domain.NewAvailability(func() []domain.Hold { return []domain.Hold{{Note: "maintenance"}} }, false, 0)
	on, marks = see()
	assert.Equal(t, "held", on.Paused)
	assert.Equal(t, []ModelMark{{State: modelInstalled}}, marks)
}
