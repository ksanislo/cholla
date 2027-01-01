package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// choiceFleet is two hosts behind the real priority balancer and its loaded-model
// state, reached through each route's real handler.
type choiceFleet struct {
	loaded  map[string][]string // by host name
	hosts   map[string][]string // host name to its catalogue
	aliases map[string][]string
	policy  config.QualityConfig
	noTiers bool
	ranking string // content of a ranking file, which replaces the tiers
	client  *domain.Client
	content string // of the message as JSON, "hi" if empty
	// defaultModel is default_model in the config.
	defaultModel string
	viaOlla      bool
}

type choiceResult struct {
	headers   http.Header
	body      string
	endpoint  string
	model     string // the model field the backend received
	statsName string
	stickyKey string
	status    int
}

var choiceRoutes = []string{"proxy", "provider", "anthropic", "passthrough"}

type sendFunc func(t *testing.T, route, model string, headers map[string]string) choiceResult

// start builds the application once, because loading profiles dominates a request, and
// returns a function that sends through a route with the hosts' memory as configured.
func (f choiceFleet) start(t *testing.T) sendFunc {
	t.Helper()
	log := &mockStyledLogger{}
	registry := &mockSimpleModelRegistry{strict: true, endpointsForModel: map[string][]string{}}
	var endpoints []*domain.Endpoint
	for i, name := range []string{"a", "b"} {
		if _, up := f.hosts[name]; !up {
			continue
		}
		u, err := url.Parse("http://" + name + ":8000")
		require.NoError(t, err)
		endpoints = append(endpoints, &domain.Endpoint{
			Name: name, URL: u, URLString: u.String(), Type: domain.ProfileVLLM, Status: domain.StatusHealthy,
			Priority: 100 - i, LoadedModelsURLString: u.String() + "/running",
		})
		for _, m := range f.hosts[name] {
			registry.endpointsForModel[m] = append(registry.endpointsForModel[m], u.String())
			if f.ranking != "" || f.defaultModel != "" { // a single model is looked up in lower case, which the real registry allows
				registry.endpointsForModel[strings.ToLower(m)] = registry.endpointsForModel[m]
			}
		}
	}

	var got choiceResult
	proxy := &mockProxyService{proxyFunc: func(ctx context.Context, w http.ResponseWriter, r *http.Request, candidates []*domain.Endpoint, stats *ports.RequestStats, _ logger.StyledLogger) error {
		models := balancer.NewLoadedModels(2, time.Minute)
		for _, endpoint := range endpoints {
			models.SetLoaded(endpoint.URLString, f.loaded[endpoint.Name], time.Now())
		}
		selector := balancer.NewPrioritySelector(&mockStatsCollector{}, balancer.WithLoadedModels(models))
		endpoint, err := selector.Select(ctx, candidates)
		if err != nil {
			return err
		}
		core.RewriteModelForAlias(ctx, r, endpoint)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		var sent struct{ Model string }
		if err := json.Unmarshal(body, &sent); err != nil {
			return err
		}
		got.endpoint, got.model = endpoint.Name, sent.Model
		got.statsName = core.ResolvedModelName(ctx, endpoint, stats.Model)
		got.stickyKey = constants.GetStickyKey(ctx)
		core.SetResponseHeaders(w, stats, endpoint)
		core.SetModelChoiceHeaders(w, r, endpoint)
		w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
		_, err = io.WriteString(w, `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		return err
	}}

	cfg := config.DefaultConfig()
	cfg.ModelAliases, cfg.DefaultModel = f.aliases, f.defaultModel
	if f.ranking != "" {
		cfg.ModelRankingFile = filepath.Join(t.TempDir(), "ranking.yaml")
		require.NoError(t, os.WriteFile(cfg.ModelRankingFile, []byte(f.ranking), 0o600))
		cfg.Proxy.LoadBalancer = "priority"
	} else if !f.noTiers {
		cfg.QualityTiers = []config.QualityTier{
			{Name: "Frontier", Models: []string{"Huge"}},
			{Name: "agent", Models: []string{"Big", "Big-B"}},
			{Name: "chat", Models: []string{"Small", "Small-B"}},
			{Name: "tiny", Models: []string{"Nano"}},
		}
	}
	cfg.Quality = f.policy
	cfg.Proxy.StickySessions = config.StickySessionConfig{Enabled: true, KeySources: []string{"session_header"}}
	require.NoError(t, cfg.Validate())
	// Profiles load relative to the working directory, and only the shipped ones know vLLM.
	if _, err := os.Stat("config/profiles"); err != nil {
		t.Chdir("../../..")
	}
	app, err := NewApplication(t.Context(), cfg, proxy, &mockStatsCollector{}, registry,
		&mockDiscoveryServiceWithHealthy{endpoints: endpoints}, &mockEndpointRepository{}, nil, log)
	require.NoError(t, err)

	return func(t *testing.T, route, model string, headers map[string]string) choiceResult {
		t.Helper()
		got = choiceResult{}
		path := map[string]string{
			"proxy": "/olla/proxy/v1/chat/completions", "provider": "/olla/vllm/v1/chat/completions",
			"anthropic": "/olla/anthropic/v1/messages", "passthrough": "/olla/anthropic/v1/messages",
		}[route]
		body := fmt.Sprintf(`{"model":%q,"max_tokens":5,"messages":[{"role":"user","content":%s}]}`, model, cmp.Or(f.content, `"hi"`))
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
		req.Header.Set(constants.HeaderXOllaSessionID, "s")
		if f.client != nil {
			req = req.WithContext(domain.WithClient(req.Context(), f.client))
		}
		if f.viaOlla {
			req = req.WithContext(domain.WithViaOlla(req.Context()))
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		switch route {
		case "proxy":
			app.proxyHandler(w, req.WithContext(constants.WithRoutePrefix(req.Context(), "/olla/proxy/")))
		case "provider":
			app.providerProxyHandler(w, req)
		default:
			translatorCfg := cfg.Translators.Anthropic
			translatorCfg.PassthroughEnabled = route == "passthrough"
			trans, err := anthropic.NewTranslator(log, translatorCfg)
			require.NoError(t, err)
			app.translationHandler(trans).ServeHTTP(w, req)
		}
		got.status, got.headers, got.body = w.Code, w.Header(), w.Body.String()
		return got
	}
}

func minQuality(tier string) map[string]string {
	return map[string]string{constants.HeaderXOllaMinQuality: tier}
}

func TestModelChoiceOnEveryRoute(t *testing.T) {
	both := func(models ...string) map[string][]string { return map[string][]string{"a": models, "b": models} }
	everything := both("Huge", "Big", "Big-B", "Small", "Nano", "Embed")
	group := map[string][]string{"default": {"Small", "Big"}, "mixed": {"Embed", "Nano", "Big-B"}}

	tests := []struct {
		name     string
		fleet    choiceFleet
		model    string
		header   string
		want     string // endpoint:model
		degraded string
	}{
		{name: "alias: loaded member", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Big"}}}, model: "default", want: "b:Big"},
		{name: "alias: primary when nothing is loaded", fleet: choiceFleet{hosts: everything}, model: "default", want: "a:Small"},

		{name: "class: loaded member of the tier", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Big-B"}}}, model: "min:agent", want: "b:Big-B"},
		{name: "class: loaded better tier", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Huge"}}}, model: "min:chat", want: "b:Huge"},
		{name: "class: loaded lower tier beats an empty host", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Small"}}}, model: "min:chat", want: "b:Small"},
		{name: "class: loaded model below the floor does not count", fleet: choiceFleet{hosts: both("Big", "Small"), loaded: map[string][]string{"b": {"Small"}}}, model: "min:agent", want: "a:Big"},
		{name: "class: loaded unranked model does not count", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Embed"}}}, model: "min:tiny", want: "a:Huge"},
		{name: "class: best tier first in ranking order", fleet: choiceFleet{hosts: both("Small", "Big-B", "Big")}, model: "min:chat", want: "a:Big"},
		{name: "class: tier names ignore case", fleet: choiceFleet{hosts: everything}, model: "MIN:FRONTIER", want: "a:Huge"},

		{name: "header: preferred model", fleet: choiceFleet{hosts: everything}, model: "Big-B", header: "chat", want: "a:Big-B"},
		{name: "header: loaded substitute", fleet: choiceFleet{hosts: everything, loaded: map[string][]string{"b": {"Big"}}}, model: "Big-B", header: "Chat", want: "b:Big"},
		{name: "header: named model below the floor is replaced", fleet: choiceFleet{hosts: both("Big", "Small"), loaded: map[string][]string{"b": {"Small"}}}, model: "Small", header: "agent", want: "a:Big"},
		{name: "header: alias members in their order", fleet: choiceFleet{hosts: everything}, model: "default", header: "chat", want: "a:Small"},
		{name: "header: unranked alias members are left out", fleet: choiceFleet{hosts: everything}, model: "mixed", header: "agent", want: "a:Big-B"},
		{name: "header and class: the stricter wins", fleet: choiceFleet{hosts: everything}, model: "min:tiny", header: "frontier", want: "a:Huge"},

		{name: "marker: best tier below", fleet: choiceFleet{hosts: map[string][]string{"a": {"Nano"}, "b": {"Nano", "Small"}}, loaded: map[string][]string{"a": {"Nano"}}}, model: "min:agent", want: "b:Small", degraded: "min=agent got=chat"},
		{name: "marker: named model first within its tier", fleet: choiceFleet{hosts: both("Small", "Small-B")}, model: "Small-B", header: "agent", want: "a:Small-B", degraded: "min=agent got=chat"},
		{name: "fallback model", fleet: choiceFleet{hosts: both("Small", "Nano"), policy: config.QualityConfig{Degrade: "fallback", FallbackModel: "Nano"}}, model: "min:Frontier", want: "a:Nano", degraded: "min=Frontier got=tiny"},
		{name: "fallback alias", fleet: choiceFleet{hosts: both("Small", "Embed"), loaded: map[string][]string{"b": {"Embed"}}, policy: config.QualityConfig{Degrade: "fallback", FallbackModel: "mixed"}}, model: "min:agent", want: "b:Embed", degraded: "min=agent got=unranked"},
	}
	for _, tt := range tests {
		tt.fleet.aliases = group
		send := tt.fleet.start(t)
		for _, route := range choiceRoutes {
			t.Run(tt.name+"/"+route, func(t *testing.T) {
				headers := map[string]string{}
				if tt.header != "" {
					headers = minQuality(tt.header)
				}
				got := send(t, route, tt.model, headers)
				require.Equal(t, http.StatusOK, got.status, got.body)
				assert.Equal(t, tt.want, got.endpoint+":"+got.model)
				assert.Equal(t, got.model, got.statsName, "stats must name the model that answered")
				assert.Equal(t, got.model, got.headers.Get(constants.HeaderXOllaModel))
				assert.Equal(t, route == "passthrough", got.headers.Get(constants.HeaderXOllaMode) == "passthrough")
				assert.Equal(t, tt.degraded, got.headers.Get(constants.HeaderXOllaDegraded))
			})
		}
	}
}

// A header on an unranked model must not turn, say, an embedding call into a chat.
func TestQualityFloorLeavesUnrankedModelsAlone(t *testing.T) {
	fleet := choiceFleet{hosts: map[string][]string{"a": {"Big"}, "b": {"embed", "Big"}}, loaded: map[string][]string{"a": {"Big"}}}
	send := fleet.start(t)
	for _, route := range choiceRoutes {
		got := send(t, route, "embed", minQuality("agent"))
		assert.Equal(t, http.StatusOK, got.status, got.body)
		assert.Equal(t, "b:embed", got.endpoint+":"+got.model, route)
		assert.Empty(t, got.headers.Get(constants.HeaderXOllaDegraded), route)
	}
}

func TestQualityErrorsUseEachRoutesFormat(t *testing.T) {
	low := map[string][]string{"a": {"Nano"}}
	tests := []struct {
		name    string
		fleet   choiceFleet
		model   string
		header  string
		status  int
		code    string
		message string
	}{
		{"unknown tier in the model name", choiceFleet{hosts: low}, "min:genius", "", http.StatusBadRequest, "unknown_quality_tier", "Frontier, agent, chat, tiny"},
		{"unknown tier in the header", choiceFleet{hosts: low}, "Nano", "genius", http.StatusBadRequest, "unknown_quality_tier", "genius"},
		{"header without a ranking", choiceFleet{hosts: low, noTiers: true}, "Nano", "agent", http.StatusBadRequest, "unknown_quality_tier", "no quality tiers"},
		{"reject policy", choiceFleet{hosts: low, policy: config.QualityConfig{Degrade: "reject"}}, "min:agent", "", http.StatusServiceUnavailable, "quality_unavailable", "requested quality"},
		{"marker with nothing ranked", choiceFleet{hosts: map[string][]string{"a": {"Embed"}}}, "min:agent", "", http.StatusServiceUnavailable, "quality_unavailable", "requested quality"},
		{"fallback also unavailable", choiceFleet{hosts: low, policy: config.QualityConfig{Degrade: "fallback", FallbackModel: "Small"}}, "min:agent", "", http.StatusServiceUnavailable, "quality_unavailable", "requested quality"},
	}
	for _, tt := range tests {
		send := tt.fleet.start(t)
		for _, route := range choiceRoutes {
			t.Run(tt.name+"/"+route, func(t *testing.T) {
				headers := map[string]string{}
				if tt.header != "" {
					headers = minQuality(tt.header)
				}
				got := send(t, route, tt.model, headers)
				assert.Equal(t, tt.status, got.status)
				assert.Empty(t, got.endpoint, "must not reach a backend")
				assert.Empty(t, got.headers.Get(constants.HeaderXOllaDegraded))

				var body struct {
					Type  string
					Error struct{ Type, Code, Message string }
				}
				require.NoError(t, json.Unmarshal([]byte(got.body), &body), got.body)
				assert.Contains(t, body.Error.Message, tt.message)
				if route == "anthropic" || route == "passthrough" {
					assert.Equal(t, "error", body.Type)
				} else {
					assert.Equal(t, tt.code, body.Error.Code)
				}
			})
		}
	}
}

func TestQualityStickyKeyIsStable(t *testing.T) {
	send := choiceFleet{hosts: map[string][]string{"a": {"Huge", "Big", "big", "Small"}}}.start(t)
	for _, route := range choiceRoutes {
		class := send(t, route, "min:frontier", nil).stickyKey
		require.NotEmpty(t, class)
		assert.Equal(t, class, send(t, route, "Min:Frontier", nil).stickyKey, route)

		// The key follows the name the client sends, so changing the floor keeps the chat.
		named := send(t, route, "Big", nil).stickyKey
		assert.Equal(t, named, send(t, route, "Big", minQuality("chat")).stickyKey, route)
		assert.Equal(t, named, send(t, route, "Big", minQuality("agent")).stickyKey, route)
	}
}

func TestClassPrefixIsOrdinaryWithoutARanking(t *testing.T) {
	send := choiceFleet{hosts: map[string][]string{"a": {"min:7b"}}, noTiers: true}.start(t)
	got := send(t, "proxy", "min:7b", nil)
	assert.Equal(t, http.StatusOK, got.status, got.body)
	assert.Equal(t, "min:7b", got.model)
}

func TestWriteAPIError_OllamaFormat(t *testing.T) {
	w := httptest.NewRecorder()
	writeAPIError(w, "/api/chat", http.StatusBadRequest, "code", "bad tier")
	assert.JSONEq(t, `{"error":"bad tier"}`, w.Body.String())
}
