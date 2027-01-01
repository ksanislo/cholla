package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/converter"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

const (
	aliceKey = "alice-key-0123456789"
	bobKey   = "bob-key-0123456789"
)

// newClientFleet puts keys in front of the route-table fleet. alice may use the Ollama
// and vLLM backends, bob only LM Studio. The fleet's discovery ignores the client, so
// what is tested here holds even if a strategy or refresh returns other endpoints.
func newClientFleet(t *testing.T, passthrough bool, change func(*config.Config)) (*ctxKeysFleet, http.Handler) {
	t.Helper()
	f := newCtxKeysFleet(t, passthrough, false)
	cfg := config.DefaultConfig()
	cfg.Discovery.Static.Endpoints = []config.EndpointConfig{{Name: "ollama-1"}, {Name: "vllm-1"}, {Name: "lmstudio-1"}}
	cfg.Clients = []config.ClientConfig{
		{Name: "alice", Key: aliceKey, Keychain: map[string]config.KeychainEntry{"ollama-1": {Key: "alice-on-ollama"}, "vllm-1": {Key: "alice-on-vllm"}}},
		{Name: "bob", Key: bobKey, Keychain: map[string]config.KeychainEntry{"lmstudio-1": {Key: "bob-on-lmstudio"}}},
	}
	if change != nil {
		change(cfg)
	}
	require.NoError(t, cfg.Validate())
	f.app.Config = cfg

	reg := f.app.routeRegistry
	reg.RegisterWithMethod("/internal/health", f.app.healthHandler, "health", http.MethodGet)
	reg.RegisterWithMethod("/internal/process", func(http.ResponseWriter, *http.Request) {}, "process", http.MethodGet)
	reg.RegisterWithMethod("/internal/stats/queue", f.app.queueStatsHandler, "queue", http.MethodGet)
	reg.RegisterWithMethod("/internal/stats/requests", f.app.requestStatsHandler, "requests", http.MethodGet)
	reg.RegisterWithMethod(historyPath, f.app.historyHandler, "history", http.MethodGet)
	f.app.converterFactory = converter.NewConverterFactory()
	trans, err := anthropic.NewTranslator(f.styledLogger, config.AnthropicTranslatorConfig{})
	require.NoError(t, err)
	reg.RegisterWithMethod("/olla/models", f.app.unifiedModelsHandler, "unified", http.MethodGet)
	reg.RegisterWithMethod("/olla/proxy/v1/models", f.app.openaiModelsHandler, "models", http.MethodGet)
	reg.RegisterWithMethod("/olla/anthropic/v1/models", f.app.translatorModelsHandler(trans), "models", http.MethodGet)
	if cfg.Server.RootRoutes {
		f.app.registerRootRoutes()
	}
	mux := http.NewServeMux()
	reg.WireUp(mux)
	clients, err := security.NewClientRegistry(cfg)
	require.NoError(t, err)
	f.app.SetMembers(&Members{Config: f.app.Config, Clients: clients})
	return f, f.app.RequireClientKey(mux)
}

func sendAs(h http.Handler, method, path, key, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	for _, c := range change {
		c(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func chatBody(model string) string {
	return `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
}

func TestClients_EveryRouteUsesTheKeychain(t *testing.T) {
	t.Parallel()
	for _, passthrough := range []bool{true, false} {
		f, h := newClientFleet(t, passthrough, nil)
		for _, tt := range []struct {
			name, path, key, model string
			backend                *recordingBackend // nil when refused
			want                   string
		}{
			{"proxy", "/olla/proxy/v1/chat/completions", aliceKey, "mistral-small3.2", f.ollama, "alice-on-ollama"},
			{"proxy, second host", "/olla/proxy/v1/chat/completions", aliceKey, ctxKeysVllmModel, f.providers[domain.ProfileVLLM], "alice-on-vllm"},
			{"provider", "/olla/ollama/v1/chat/completions", aliceKey, "mistral-small3.2", f.ollama, "alice-on-ollama"},
			{"anthropic", "/olla/anthropic/v1/messages", aliceKey, "mistral-small3.2", f.ollama, "alice-on-ollama"},
			{"other client", "/olla/proxy/v1/chat/completions", bobKey, lmStudioTarget, f.lmStudio, "bob-on-lmstudio"},
			{"alias spanning both", "/olla/proxy/v1/chat/completions", bobKey, aliasFleetChat, f.lmStudio, "bob-on-lmstudio"},
			{"no model", "/olla/proxy/v1/chat/completions", bobKey, "", f.lmStudio, "bob-on-lmstudio"},
			{"model on another's host", "/olla/proxy/v1/chat/completions", bobKey, "mistral-small3.2", nil, ""},
			{"alias to another's host", "/olla/proxy/v1/chat/completions", bobKey, aliasOllamaChat, nil, ""},
			{"another's provider", "/olla/ollama/v1/chat/completions", bobKey, "mistral-small3.2", nil, ""},
			{"another's provider, no model", "/olla/ollama/v1/chat/completions", bobKey, "", nil, ""},
			{"anthropic, another's host", "/olla/anthropic/v1/messages", bobKey, "mistral-small3.2", nil, ""},
		} {
			t.Run(tt.name, func(t *testing.T) {
				before := map[*recordingBackend]int{}
				for _, b := range f.providers {
					before[b] = len(b.recorded())
				}
				w := sendAs(h, http.MethodPost, tt.path, tt.key, chatBody(tt.model))
				for _, b := range f.providers {
					hits := b.recorded()[before[b]:]
					if b != tt.backend {
						assert.Empty(t, hits, "%s must not be used", b.name)
						continue
					}
					require.Len(t, hits, 1, w.Body.String())
					assert.Equal(t, []string{"Bearer " + tt.want}, hits[0].header["Authorization"])
					assert.Empty(t, hits[0].header["X-Api-Key"])
				}
				if tt.backend == nil {
					assert.Contains(t, []int{http.StatusNotFound, http.StatusServiceUnavailable}, w.Code, w.Body.String())
				} else {
					assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
				}
			})
		}
		lines := f.logs.recordsFor(t, "Request completed")
		require.NotEmpty(t, lines)
		assert.Equal(t, "alice", lines[0]["client"])
		f.logs.mu.Lock()
		assert.NotContains(t, f.logs.buf.String(), aliceKey)
		assert.NotContains(t, f.logs.buf.String(), "alice-on-")
		f.logs.mu.Unlock()
	}
}

func TestClients_KeyRequired(t *testing.T) {
	t.Parallel()
	_, h := newClientFleet(t, true, nil)
	from := func(addr, host string, headers ...string) func(*http.Request) {
		return func(r *http.Request) {
			r.RemoteAddr, r.Host = addr, host
			for i := 0; i < len(headers); i += 2 {
				r.Header.Set(headers[i], headers[i+1])
			}
		}
	}
	local := from("127.0.0.1:5000", "localhost:40114")

	for _, tt := range []struct {
		name, method, path, key string
		change                  func(*http.Request)
		want                    int
	}{
		{"health", "GET", "/internal/health", "", nil, 200},
		{"no key", "POST", "/olla/proxy/v1/chat/completions", "", local, 401},
		{"wrong key", "POST", "/olla/proxy/v1/chat/completions", "wrong", nil, 401},
		{"unknown path", "GET", "/nothing", "", nil, 401},
		{"status, remote", "GET", "/internal/process", "", nil, 401},
		{"status, remote with key", "GET", "/internal/process", bobKey, nil, 200},
		{"status, dashboard policy", "GET", "/internal/process", "", local, 200},
		{"status, wrong key", "GET", "/internal/process", "wrong", local, 401},
		{"status, write", "POST", "/internal/process", "", local, 401},
		{"status, other host name", "GET", "/internal/process", "", from("127.0.0.1:5000", "evil.test"), 401},
		{"status, behind a proxy", "GET", "/internal/process", "", from("127.0.0.1:5000", "localhost", "X-Forwarded-For", "203.0.113.9"), 401},
		{"status, behind an RFC 7239 proxy", "GET", "/internal/process", "", from("127.0.0.1:5000", "localhost", "Forwarded", "for=203.0.113.9"), 401},
		{"status, another site's script", "GET", "/internal/process", "", from("127.0.0.1:5000", "localhost", "Origin", "https://evil.test"), 401},
		{"path that cleans to another", "POST", "/internal/health/../../olla/proxy/v1/chat/completions", "", nil, 401},
	} {
		t.Run(tt.name, func(t *testing.T) {
			change := tt.change
			if change == nil {
				change = func(*http.Request) {}
			}
			assert.Equal(t, tt.want, sendAs(h, tt.method, tt.path, tt.key, chatBody("mistral-small3.2"), change).Code)
		})
	}

	t.Run("dashboard off", func(t *testing.T) {
		_, h := newClientFleet(t, true, func(c *config.Config) { c.Dashboard.Enabled = false })
		assert.Equal(t, 401, sendAs(h, "GET", "/internal/process", "", "", local).Code)
	})
}

func TestClients_RejectionFormats(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, func(c *config.Config) { c.Clients[0].RequestsPerMinute = 1 })
	trans, err := anthropic.NewTranslator(f.styledLogger, config.AnthropicTranslatorConfig{})
	require.NoError(t, err)
	f.app.routeRegistry.RegisterTranslatorRoute("/olla/anthropic/v1/messages", http.NotFound, "", "POST",
		translatorRejectWriter(trans), 0)

	sendAs(h, "POST", "/olla/proxy/v1/chat/completions", aliceKey, chatBody("mistral-small3.2"))
	for _, tt := range []struct {
		path, openai, anthropic string
	}{
		{path: "/olla/proxy/v1/chat/completions", openai: "x"},
		{path: "/olla/ollama/v1/chat/completions", openai: "x"},
		{path: "/olla/anthropic/v1/messages", anthropic: "x"},
		{path: "/olla/ollama/api/chat"},
	} {
		for key, want := range map[string]struct {
			status int
			typ    string
		}{"": {401, "authentication_error"}, aliceKey: {429, "rate_limit_error"}} {
			t.Run(tt.path+want.typ, func(t *testing.T) {
				w := sendAs(h, "POST", tt.path, key, chatBody("mistral-small3.2"))
				require.Equal(t, want.status, w.Code)
				assert.NotEmpty(t, w.Header().Get(constants.HeaderXOllaRequestID))
				if want.status == 429 {
					assert.NotEmpty(t, w.Header().Get("Retry-After"))
				}
				var body struct {
					Type  string
					Error any
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				if tt.openai == "" && tt.anthropic == "" {
					assert.IsType(t, "", body.Error)
					return
				}
				detail, ok := body.Error.(map[string]any)
				require.True(t, ok, w.Body.String())
				assert.Equal(t, want.typ, detail["type"])
				assert.Equal(t, tt.anthropic != "", body.Type == "error")
			})
		}
	}

	// Polling a list does not use the allowance up, or need any left.
	assert.NotEqual(t, 429, sendAs(h, "GET", "/olla/ollama/api/ps", aliceKey, "").Code)
	assert.Equal(t, 200, sendAs(h, "POST", "/olla/proxy/v1/chat/completions", bobKey, chatBody(lmStudioTarget)).Code, "limits are per client")
}

// Taking a waiting request back is no request of the user's, and only the key's owner can.
func TestClients_GiveBack(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, func(c *config.Config) { c.Clients[0].RequestsPerMinute = 1 })
	var asked []string
	f.app.SetGiveBackFn(func(client *domain.Client, id string) bool {
		asked = append(asked, client.Name+" "+id)
		return client.Name == "alice"
	})
	mux := http.NewServeMux()
	mux.HandleFunc(domain.FleetPath, f.app.fleetHandler)
	h := f.app.RequireClientKey(mux)
	const path = domain.FleetPath + "?recall=x"
	for range 3 {
		w := sendAs(h, "POST", path, aliceKey, "")
		assert.Equal(t, 200, w.Code)
		assert.JSONEq(t, `{"given_back":true}`, w.Body.String())
	}
	assert.JSONEq(t, `{"given_back":false}`, sendAs(h, "POST", path, bobKey, "").Body.String())
	assert.Equal(t, 401, sendAs(h, "POST", path, "", "").Code)
	assert.Equal(t, 401, sendAs(h, "POST", path, "wrong", "").Code)
	assert.NotContains(t, sendAs(h, "GET", path, aliceKey, "").Body.String(), "given_back")
	assert.Equal(t, []string{"alice x", "alice x", "alice x", "bob x"}, asked)

	// The request that waits is still hers when her key is another one. Bob is gone.
	asked = nil
	changed := *f.app.Config
	changed.Clients = slices.Clone(changed.Clients[:1])
	changed.Clients[0].Key = "alice-has-a-new-key"
	clients, err := security.NewClientRegistry(&changed)
	require.NoError(t, err)
	f.app.SetMembers(&Members{Config: &changed, Clients: clients})
	assert.Equal(t, 401, sendAs(h, "POST", path, aliceKey, "").Code)
	assert.Equal(t, 401, sendAs(h, "POST", path, bobKey, "").Code)
	assert.Equal(t, 200, sendAs(h, "POST", path, "alice-has-a-new-key", "").Code)
	assert.Equal(t, []string{"alice x"}, asked)
}

func TestClients_VisibleModels(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, nil)
	app := f.app
	urls := map[string]string{}
	for _, name := range []string{domain.ProfileOllama, domain.ProfileLmStudio} {
		urls[name] = f.providers[name].url()
	}
	shared := &domain.UnifiedModel{ID: "shared", Aliases: []domain.AliasEntry{{Name: "ours"}, {Name: "theirs"}, {Name: "general"}},
		SourceEndpoints: []domain.SourceEndpoint{{EndpointURL: urls[domain.ProfileOllama], NativeName: "theirs"}, {EndpointURL: urls[domain.ProfileLmStudio], NativeName: "ours"}}}
	hidden := &domain.UnifiedModel{ID: "hidden", SourceEndpoints: []domain.SourceEndpoint{{EndpointURL: urls[domain.ProfileOllama]}}}
	models := []*domain.UnifiedModel{shared, hidden}

	bob := &domain.Client{Name: "bob", Keychain: map[string]domain.ClientCredential{"lmstudio-1": {}}}
	got, err := app.visibleModels(domain.WithClient(t.Context(), bob), models)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, []domain.AliasEntry{{Name: "ours"}, {Name: "general"}}, got[0].Aliases)
	require.Len(t, got[0].SourceEndpoints, 1)
	assert.Equal(t, urls[domain.ProfileLmStudio], got[0].SourceEndpoints[0].EndpointURL)
	assert.Len(t, shared.SourceEndpoints, 2, "the registry's own model must not change")

	got, err = app.visibleModels(t.Context(), models)
	require.NoError(t, err)
	assert.Equal(t, models, got)

	byEndpoint, err := app.visibleModelMap(domain.WithClient(t.Context(), bob))
	require.NoError(t, err)
	assert.Len(t, byEndpoint, 1)
	assert.Contains(t, byEndpoint, urls[domain.ProfileLmStudio])
}

// What came through an Olla goes to no peer, and so hears of none in any list.
func TestLists_WithoutPeersViaOlla(t *testing.T) {
	t.Parallel()
	const peer = "llamacpp-1"
	for _, withClients := range []bool{true, false} {
		f, _ := newClientFleet(t, true, nil)
		app := f.app
		if app.statsCollector == nil {
			app.statsCollector = stats.NewCollector(f.styledLogger)
		}
		endpoints, err := app.repository.GetAll(t.Context())
		require.NoError(t, err)
		client := &domain.Client{Name: "alice", Keychain: map[string]domain.ClientCredential{}}
		for _, endpoint := range endpoints {
			endpoint.Peer = endpoint.Name == peer
			client.Keychain[endpoint.Name] = domain.ClientCredential{Shared: true}
		}
		trans, err := anthropic.NewTranslator(f.styledLogger, config.AnthropicTranslatorConfig{})
		require.NoError(t, err)
		for name, tt := range map[string]struct {
			handler   http.HandlerFunc
			target    string
			peer, own string
		}{
			"unified":             {app.unifiedModelsHandler, "/olla/models", ctxKeysLlamacppModel, ctxKeysVllmModel},
			"unified, all":        {app.unifiedModelsHandler, "/olla/models?include_unavailable=true", ctxKeysLlamacppModel, ctxKeysVllmModel},
			"one by name":         {app.unifiedModelByAliasHandler, "/olla/models/" + ctxKeysLlamacppModel, peer, "found"},
			"openai":              {app.openaiModelsHandler, "/olla/proxy/v1/models", ctxKeysLlamacppModel, ctxKeysVllmModel},
			"anthropic":           {app.translatorModelsHandler(trans), "/olla/anthropic/v1/models", ctxKeysLlamacppModel, ctxKeysVllmModel},
			"status":              {app.statusHandler, "/internal/status", peer, "vllm-1"},
			"status of endpoints": {app.endpointsStatusHandler, "/internal/status/endpoints", peer, "vllm-1"},
			"status of models":    {app.modelsStatusHandler, "/internal/status/models?catalogue=true", peer, "vllm-1"},
		} {
			ask := func(ctx context.Context) string {
				if withClients {
					ctx = domain.WithClient(ctx, client)
				}
				w := httptest.NewRecorder()
				tt.handler(w, httptest.NewRequest(http.MethodGet, tt.target, nil).WithContext(ctx))
				return w.Body.String()
			}
			assert.Contains(t, ask(t.Context()), tt.peer, name)
			via := ask(domain.WithViaOlla(t.Context()))
			assert.NotContains(t, via, tt.peer, name)
			assert.Contains(t, via, tt.own, name)
		}
	}
}

func TestClients_StickyKeysAreSeparate(t *testing.T) {
	t.Parallel()
	app := rankApp()
	app.Config.Proxy.StickySessions = config.StickySessionConfig{Enabled: true, KeySources: []string{"session_header", "conversation"}}
	key := func(client string, header string) string {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody("m")))
		if header != "" {
			r.Header.Set(constants.HeaderXOllaSessionID, header)
		}
		ctx := r.Context()
		if client != "" {
			ctx = domain.WithClient(ctx, &domain.Client{Name: client})
		}
		ctx, _, _ = app.injectStickyKey(ctx, r, "m")
		require.NotEmpty(t, constants.GetStickyKey(ctx))
		return constants.GetStickyKey(ctx)
	}
	for _, session := range []string{"", "same-session"} {
		assert.Equal(t, key("alice", session), key("alice", session))
		assert.NotEqual(t, key("alice", session), key("bob", session))
		assert.NotEqual(t, key("alice", session), key("", session))
	}
}

func TestCapBodyRank(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body, want string
		limit            int
	}{
		{"lower claim", `{"priority":2, "x":1}`, "", 3},
		{"equal claim", `{"priority":3}`, "", 3},
		{"no claim", `{"x":1}`, "", 3},
		{"number", ` {"a":[1, 2], "priority" : 9 , "b":"é"} `, ` {"a":[1, 2], "priority" : 3 , "b":"é"} `, 3},
		{"digit string", `{"priority":"9"}`, `{"priority":"3"}`, 3},
		{"word", `{"priority":"High"}`, `{"priority":"low"}`, 3},
		{"word to normal", `{"priority":"high"}`, `{"priority":"normal"}`, 6},
		{"repeats", `{"priority":1,"priority":9,"priority":"high"}`, `{"priority":1,"priority":3,"priority":"low"}`, 3},
		{"escaped name", `{"pr\u0069ority":9}`, `{"pr\u0069ority":3}`, 3},
		{"nested is not a claim", `{"x":{"priority":9}}`, "", 3},
		{"unknown number", `{"priority":100,"y":"urgent"}`, `{"priority":3,"y":"urgent"}`, 3},
		{"fraction", `{"priority":9.5}`, `{"priority":3}`, 3},
		{"exponent", `{"priority":0.9e1}`, `{"priority":3}`, 3},
		{"number in a string", `{"priority":"9.0"}`, `{"priority":"3"}`, 3},
		{"signed string", `{"priority":"+9"}`, `{"priority":"3"}`, 3},
		{"unknown word", `{"priority":"urgent"}`, `{"priority":"low"}`, 3},
		{"other types", `{"priority":[9],"priority":{"a":9},"priority":true}`, `{"priority":3,"priority":3,"priority":3}`, 3},
		{"null is no claim", `{"priority":null}`, "", 3},
		{"other case", `{"Priority":9,"PRIORITY":"high"}`, `{"Priority":3,"PRIORITY":"low"}`, 3},
		{"zero", `{"priority":1}`, `{"priority":0}`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := []byte(tt.body)
			got, _ := capBodyRank(in, "priority", tt.limit)
			want := tt.want
			if want == "" {
				want = tt.body
				if len(in) > 0 {
					assert.Same(t, &in[0], &got[0], "an unchanged body must not be copied")
				}
			}
			assert.Equal(t, want, string(got))
			assert.Equal(t, tt.body, string(in), "the input may be shared")
		})
	}
}

func FuzzCapBodyRank(f *testing.F) {
	for _, seed := range []string{`{"priority":9}`, `{"priority":"high","priority":8}`, `{"a":{,"priority":9`, `{"x":NaN,"priority":9}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if !json.Valid(body) || body[0] != '{' {
			return
		}
		got, _ := capBodyRank(body, "priority", 3)
		var fields map[string]any
		if err := json.Unmarshal(got, &fields); err != nil {
			t.Fatalf("%q became %q: %v", body, got, err)
		}
		if rank, ok := fields["priority"].(float64); ok && rank > 3 {
			t.Fatalf("%q still claims %v in %q", body, rank, got)
		}
	})
}

func TestClients_MaxRank(t *testing.T) {
	t.Parallel()
	limit := 3
	for _, tt := range []struct {
		name, priority, saguaro, body string
		wantP, wantS, wantBody, rank  string
	}{
		{"silent", "", "", "", "low", "low", "", "1"},
		{"within the cap", "1", "low", `1`, "1", "low", `1`, "1"},
		{"headers", "9", "high", "", "3", "low", "", "3"},
		{"body", "", "", `9`, "low", "low", `3`, "3"},
		{"low body, high header", "", "high", `1`, "low", "low", `1`, "1"},
	} {
		for _, path := range []string{"/olla/proxy/v1/chat/completions", "/olla/ollama/v1/chat/completions", "/olla/anthropic/v1/messages"} {
			for _, enabled := range []bool{true, false} {
				t.Run(tt.name+path, func(t *testing.T) {
					t.Parallel()
					f, h := newClientFleet(t, true, func(c *config.Config) {
						c.Clients[0].MaxRank = &limit
						c.Proxy.RankRouting = rankConfig()
						c.Proxy.RankRouting.Enabled = enabled
					})
					body := chatBody("mistral-small3.2")
					if tt.body != "" {
						body = strings.TrimSuffix(body, "}") + `,"priority":` + tt.body + `}`
					}
					w := sendAs(h, "POST", path, aliceKey, body, func(r *http.Request) {
						for name, value := range map[string]string{"X-Priority-Rank": tt.priority, "X-Saguaro-Priority": tt.saguaro} {
							if value != "" {
								r.Header.Set(name, value)
							}
						}
					})
					require.Equal(t, 200, w.Code, w.Body.String())
					hits := f.ollama.recorded()
					require.Len(t, hits, 1)
					assert.Equal(t, tt.wantP, hits[0].header.Get("X-Priority-Rank"))
					assert.Equal(t, tt.wantS, hits[0].header.Get("X-Saguaro-Priority"))
					if tt.wantBody != "" {
						assert.Contains(t, hits[0].rawBody, `"priority":`+tt.wantBody)
					} else {
						assert.NotContains(t, hits[0].rawBody, "priority")
					}
					if enabled {
						assert.Equal(t, tt.rank, w.Header().Get(constants.HeaderXOllaRank))
					}
				})
			}
		}
	}
}

// Without a max_rank a client may claim what normal work has. What nobody has written is no reason
// to refuse a body that cannot be checked.
func TestClients_UsualMaxRank(t *testing.T) {
	t.Parallel()
	nine := 9
	for _, tt := range []struct {
		name, claim string
		written     *int
		usual       int
		want        string
	}{
		{"above", "9", nil, 5, "5"},
		{"word", "high", nil, 5, "normal"},
		{"within", "2", nil, 5, "2"},
		{"nothing", "", nil, 5, ""},
		{"written", "9", &nine, 5, "9"},
		{"a higher default for everybody", "9", nil, 7, "7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, h := newClientFleet(t, true, func(c *config.Config) {
				c.Clients[0].MaxRank = tt.written
				c.Proxy.RankRouting = config.RankRoutingConfig{Headers: []string{"X-Priority-Rank"}, DefaultRank: tt.usual}
			})
			w := sendAs(h, "POST", "/olla/proxy/v1/chat/completions", aliceKey, chatBody("mistral-small3.2"), func(r *http.Request) {
				if tt.claim != "" {
					r.Header.Set("X-Priority-Rank", tt.claim)
				}
			})
			require.Equal(t, 200, w.Code, w.Body.String())
			hits := f.ollama.recorded()
			require.Len(t, hits, 1)
			assert.Equal(t, tt.want, hits[0].header.Get("X-Priority-Rank"))
		})
	}

	// To a host that reads numbers, a request that says nothing stays silent.
	for claim, want := range map[string]string{"": "", "9": "5", "urgent": "5"} {
		for _, usual := range []bool{true, false} {
			five := 5
			client := domain.WithClient(t.Context(), &domain.Client{Name: "bob", MaxRank: &five, UsualMaxRank: usual})
			app := rankApp()
			app.Config.Proxy.RankRouting.RankHeader = "X-Saguaro-Rank"
			r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
			r.Header.Set("X-Saguaro-Rank", claim)
			_, err := app.capRank(client, r, nil)
			require.NoError(t, err)
			if !usual {
				want = "5"
			}
			assert.Equal(t, want, r.Header.Get("X-Saguaro-Rank"), "%q, usual %t", claim, usual)
		}
	}

	limit := 5
	usual := domain.WithClient(t.Context(), &domain.Client{Name: "bob", MaxRank: &limit, UsualMaxRank: true})
	r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	r.Header.Set("X-Priority-Rank", "9")
	got, err := rankApp().capRank(usual, r, []byte("--form"))
	require.NoError(t, err)
	assert.Equal(t, "--form", string(got))
	assert.Equal(t, "5", r.Header.Get("X-Priority-Rank"), "the headers are capped all the same")
}

func TestCapRank_WhatCannotBeChecked(t *testing.T) {
	t.Parallel()
	limit := 3
	capped := domain.WithClient(t.Context(), &domain.Client{Name: "bob", MaxRank: &limit})
	for _, tt := range []struct {
		name, body, encoding string
		want                 int
	}{
		{"object", " \n{}", "", 0},
		{"no body", "", "gzip", 0},
		{"identity", "{}", "Identity", 0},
		{"compressed", "{}", "gzip", 415},
		{"byte order mark", "\ufeff{}", "", 400},
		{"junk first", "x{}", "", 400},
		{"array", `[{"priority":9}]`, "", 400},
		{"lenient JSON", `{"x":NaN,"priority":9}`, "", 400},
		{"cut short", `{"priority":9`, "", 400},
		{"second value", `{} {"priority":9}`, "", 400},
		{"comment", `{/*"*/"priority":9/*"*/}`, "", 400},
		{"form", "priority=9", "", 400},
		{"not UTF-8", "{\"priority\xff\":9}", "", 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := rankApp()
			r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
			r.Header.Set(constants.HeaderContentType, "text/plain")
			if tt.encoding != "" {
				r.Header.Set("Content-Encoding", tt.encoding)
			}
			_, err := app.capRank(capped, r, []byte(tt.body))
			if tt.want == 0 {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Equal(t, tt.want, unreadableRankStatus(err))
			}
			got, err := app.capRank(t.Context(), r, []byte(tt.body))
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(got), "without a cap nothing changes")
		})
	}
}

func TestCapRank_Headers(t *testing.T) {
	t.Parallel()
	limit := 3
	ctx := domain.WithClient(t.Context(), &domain.Client{Name: "bob", MaxRank: &limit})
	app := rankApp()
	for value, want := range map[string]string{"9.0": "3", "+9": "3", "10": "3", "urgent": "low", "2, 9": "3", "1": "1"} {
		r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		r.Header.Set("X-Priority-Rank", value)
		r.Header["X_priority_rank"] = []string{"9"}
		_, err := app.capRank(ctx, r, nil)
		require.NoError(t, err)
		assert.Equal(t, want, r.Header.Get("X-Priority-Rank"), value)
		assert.NotContains(t, r.Header, "X_priority_rank")
	}

	// With only a body field configured, a silent request would get the backend's default.
	app.Config.Proxy.RankRouting.Headers = nil
	for body, want := range map[string]string{`{}`: `{"priority":3}`, ` {"a":1}`: ` {"priority":3,"a":1}`, `{"priority":1}`: `{"priority":1}`} {
		got, err := app.capRank(ctx, httptest.NewRequest(http.MethodPost, "/", http.NoBody), []byte(body))
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

func TestClientMayUse(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"POST /v1/chat/completions", "POST /v1/completions", "POST /v1/responses", "GET /v1/responses/resp_1", "POST /v1/messages",
		"POST /v1/messages/count_tokens", "POST /v1/embeddings", "POST /v1/rerank", "POST /v2/rerank", "POST /rerank", "POST /classify",
		"POST /tokenize", "POST /embed", "POST /predict", "POST /infill", "GET /v1/models", "HEAD /v1/models", "GET /v1/models/org/name:q4",
		"POST /api/chat", "POST /api/generate", "POST /api/embed", "POST /api/embeddings", "POST /api/show", "GET /api/tags", "GET /api/ps",
		"GET /api/version", "GET /api/v0/models", "GET /api/v0/models/m", "POST /api/v1/chat/completions", "GET /api/v1/models", "GET /info",
		"POST /engines/v1/chat/completions", "POST /engines/llama.cpp/v1/completions", "GET /engines/vllm/v1/models", "POST /anthropic/v1/messages",
	} {
		method, p, _ := strings.Cut(path, " ")
		assert.True(t, clientMayUse(method, p), path)
	}
	for _, path := range []string{
		"GET /", "POST /", "GET /unload", "POST /unload", "GET /logs", "GET /logs/stream", "GET /upstream/m/v1/models", "GET /running", "GET /metrics",
		"GET /slots", "POST /slots/0", "POST /props", "GET /props", "GET /health", "GET /model/info", "POST /key/generate",
		"POST /models/load", "POST /models/unload", "GET /models/sse", "POST /api/pull", "POST /api/push", "POST /api/create", "POST /api/copy", "DELETE /api/delete",
		"HEAD /api/blobs/sha256:1", "POST /api/v1/load", "POST /api/v1/unload", "POST /api/v1/pull", "POST /api/v1/delete", "GET /api/v1/stats",
		"POST /api/v1/models/load", "GET /api/v1/models/download/status/1", "DELETE /v1/models/m", "DELETE /v1/responses/r", "GET /v1/responses/a/b",
		"GET /v1/chat/completions", "PUT /v1/chat/completions", "POST /v1/models", "OPTIONS /v1/models",
		"GET /v1/models/../../unload", "GET /v1/models/%2e%2e/%2e%2e/unload", "GET /v1/models/..%2funload", "GET /v1/models/x;/unload", "GET /v1/models/a//b",
		`GET /v1/models/..\unload`, "GET //v1/models", "GET /v1/models/", "POST /V1/chat/completions", "POST /v1/chat/completions/",
		"GET /engines/_configure", "GET /engines/ps", "POST /engines/unload", "POST /engines/../v1/completions", "GET /engines/a/b/v1/models", "GET /engines/v1/api/tags",
	} {
		method, p, _ := strings.Cut(path, " ")
		assert.False(t, clientMayUse(method, p), path)
	}
}

func TestClients_Paths(t *testing.T) {
	t.Parallel()
	for _, all := range []bool{false, true} {
		f, h := newClientFleet(t, true, func(c *config.Config) { c.Clients[0].AllowAllPaths = all })
		for _, path := range []string{"/olla/proxy/api/v1/unload", "/olla/ollama/logs/stream", "/olla/ollama/%2e%2e/x", "/olla/ollama/v1/models/%252e%252e/unload"} {
			before := len(f.ollama.recorded()) + len(f.providers[domain.ProfileVLLM].recorded())
			w := sendAs(h, "POST", path, aliceKey, chatBody("mistral-small3.2"), func(r *http.Request) {
				*r = *r.WithContext(domain.WithViaOlla(r.Context()))
			})
			hits := len(f.ollama.recorded()) + len(f.providers[domain.ProfileVLLM].recorded()) - before
			if all {
				assert.NotEqual(t, 403, w.Code, path)
				continue
			}
			assert.Equal(t, 403, w.Code, path)
			assert.Zero(t, hits, path)
			assert.Contains(t, w.Body.String(), `"permission_error"`)
			assert.Equal(t, "true", w.Header().Get(constants.HeaderXOllaUnserved))
		}
	}
}

func TestClients_HiddenModelLooksLikeNone(t *testing.T) {
	t.Parallel()
	for _, passthrough := range []bool{true, false} {
		_, h := newClientFleet(t, passthrough, nil)
		for _, path := range []string{"/olla/proxy/v1/chat/completions", "/olla/lmstudio/v1/chat/completions", "/olla/anthropic/v1/messages"} {
			answer := func(model string) (int, string, http.Header) {
				w := sendAs(h, "POST", path, bobKey, chatBody(model))
				head := w.Header().Clone()
				head.Del(constants.HeaderXOllaRequestID)
				head.Del("Request-Id")
				return w.Code, strings.ReplaceAll(w.Body.String(), model, "MODEL"), head
			}
			hidden, hiddenBody, hiddenHead := answer("mistral-small3.2")
			none, noneBody, noneHead := answer("no-such-model")
			assert.Equal(t, 404, hidden, path+hiddenBody)
			assert.Equal(t, none, hidden, path)
			assert.Equal(t, noneBody, hiddenBody, path)
			assert.Equal(t, noneHead, hiddenHead, path)
		}
	}
}

func TestClients_ErrorsHideAddresses(t *testing.T) {
	t.Parallel()
	const address = "10.1.2.3:8080"
	failure := errors.New("dial tcp " + address + ": connection refused")
	refusal := func(status int) error {
		return fmt.Errorf("all endpoints unavailable: %w", &core.RefusalError{Endpoint: "peer", Status: status,
			Header: http.Header{"Retry-After": {"7"}, "Content-Type": {"application/json"}}, Body: []byte(`{"error":{"message":"slow down ` + address + `"}}`)})
	}
	f := newCtxKeysFleet(t, true, false)
	trans, err := anthropic.NewTranslator(f.styledLogger, config.AnthropicTranslatorConfig{})
	require.NoError(t, err)
	for _, tt := range []struct {
		err           error
		name          string
		status        int
		shown, passed bool
	}{
		{failure, "connection", 502, false, false},
		{fmt.Errorf("%w: %w", core.ErrLostAtPeer, failure), "lost at a peer", 502, false, false},
		{refusal(503), "peer failure", 503, false, true},
		{refusal(429), "peer limit", 429, true, true},
	} {
		for _, client := range []string{"", "bob"} {
			for _, translated := range []bool{false, true} {
				t.Run(fmt.Sprint(tt.name, client, translated), func(t *testing.T) {
					pr := &proxyRequest{client: client, targetPath: "/v1/chat/completions", requestLogger: f.styledLogger, stats: &ports.RequestStats{RequestID: "req-1"}}
					w := httptest.NewRecorder()
					if translated {
						f.app.writeTranslatedProxyError(w, trans, pr, tt.err)
					} else {
						f.app.answerProxyError(core.NewResponseStartedWriter(w), pr, tt.err)
					}
					assert.Equal(t, tt.status, w.Code)
					if tt.passed {
						assert.Equal(t, "7", w.Header().Get("Retry-After"))
					}
					if tt.shown {
						assert.Contains(t, w.Body.String(), address)
					} else {
						assert.NotContains(t, w.Body.String(), address)
						assert.Contains(t, w.Body.String(), "req-1")
						assert.Equal(t, errors.Is(tt.err, core.ErrLostAtPeer), strings.Contains(w.Body.String(), "may have begun"))
					}
				})
			}
		}
	}

	r := httptest.NewRequest(http.MethodGet, "/olla/ollama/api/tags", http.NoBody)
	w := httptest.NewRecorder()
	f.app.writeServerError(w, r, failure.Error())
	assert.Equal(t, 500, w.Code)
	assert.NotContains(t, w.Body.String(), address)
	w = httptest.NewRecorder()
	f.app.writeServerError(w, r.WithContext(domain.WithClient(r.Context(), &domain.Client{Name: "bob"})), failure.Error())
	assert.Equal(t, 500, w.Code)
	assert.NotContains(t, w.Body.String(), address)
	assert.Contains(t, w.Body.String(), w.Header().Get(constants.HeaderXOllaRequestID))
}

func TestUsableEndpoints(t *testing.T) {
	t.Parallel()
	all := []*domain.Endpoint{{Name: "a"}, {Name: "b"}, {Name: "peer", Peer: true}}
	names := func(profile *domain.RequestProfile) (got []string) {
		for _, e := range usableEndpoints(profileContext(profile), all) {
			got = append(got, e.Name)
		}
		return got
	}
	user := &domain.Client{Keychain: map[string]domain.ClientCredential{"a": {}, "peer": {}}}
	assert.Equal(t, []string{"a", "b", "peer"}, names(nil))
	assert.Equal(t, []string{"a", "b"}, names(&domain.RequestProfile{ViaOlla: true}))
	assert.Equal(t, []string{"a", "peer"}, names(&domain.RequestProfile{Client: user}))
	assert.Equal(t, []string{"a"}, names(&domain.RequestProfile{Client: user, ViaOlla: true}))
	// So nobody has to exclude the link at a client for the other side.
	everything := &domain.Client{Keychain: map[string]domain.ClientCredential{"a": {Shared: true}, "b": {Shared: true}, "peer": {Shared: true}}}
	assert.Equal(t, []string{"a", "b", "peer"}, names(&domain.RequestProfile{Client: everything}))
	assert.Equal(t, []string{"a", "b"}, names(&domain.RequestProfile{Client: everything, ViaOlla: true}))
}

func TestClients_TrustedNetworkAndRootRoutes(t *testing.T) {
	t.Parallel()
	const ownModel = "mistral-small3.2"
	setUp := func(t *testing.T, root bool) (*ctxKeysFleet, http.Handler) {
		f, h := newClientFleet(t, true, func(cfg *config.Config) {
			cfg.Server.RootRoutes, cfg.Dashboard.Enabled = root, false
			cfg.Clients = append(cfg.Clients, config.ClientConfig{Name: "home", TrustedNetworks: []string{"192.0.2.0/24"}, AcceptWrongKey: true,
				RequestsPerMinute: 4, Keychain: map[string]config.KeychainEntry{"ollama-1": {Key: "home-on-ollama"}}})
		})
		return f, h
	}
	from := func(addr string) func(*http.Request) { return func(r *http.Request) { r.RemoteAddr = addr } }

	_, h := setUp(t, false)
	for _, path := range []string{"/v1/chat/completions", "/v1/models", "/health"} {
		w := sendAs(h, http.MethodPost, path, aliceKey, chatBody(ownModel))
		assert.NotEqual(t, http.StatusOK, w.Code, "%s is off by default", path)
	}

	f, h := setUp(t, true)
	for _, path := range []string{"/internal/status/endpoints", "/internal/stats/queue", "/internal/process", "/version", "/olla/fleet", "/"} {
		w := sendAs(h, http.MethodGet, path, "", "")
		assert.NotEqual(t, http.StatusOK, w.Code, "%s is not opened by the network", path)
	}
	assert.Equal(t, http.StatusOK, sendAs(h, http.MethodGet, "/health", "", "", from("203.0.113.9:1")).Code)
	for _, path := range []string{"/v1/chat/completions", "/v1/models", "/v1/messages", "/v1/embeddings"} {
		method := map[bool]string{true: http.MethodGet, false: http.MethodPost}[path == "/v1/models"]
		w := sendAs(h, method, path, "", chatBody(ownModel), from("203.0.113.9:1"))
		assert.Equal(t, http.StatusUnauthorized, w.Code, "%s needs a key elsewhere", path)
	}

	for i, path := range []string{"/v1/chat/completions", "/olla/proxy/v1/chat/completions", "/v1/messages"} {
		w := sendAs(h, http.MethodPost, path, map[bool]string{true: "dummy"}[i > 0], chatBody(ownModel))
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
		got := f.ollama.recorded()
		assert.Equal(t, "Bearer home-on-ollama", got[len(got)-1].header.Get("Authorization"), "never the dummy key")
	}
	w := sendAs(h, http.MethodPost, "/v1/chat/completions", "", chatBody(lmStudioTarget))
	assert.Equal(t, http.StatusNotFound, w.Code, "not in its keychain")
	w = sendAs(h, http.MethodPost, "/v1/chat/completions", "", chatBody(ownModel))
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "its limit counts here too")
	w = sendAs(h, http.MethodPost, "/v1/chat/completions", bobKey, chatBody(lmStudioTarget))
	assert.Equal(t, http.StatusOK, w.Code, "a valid key wins")
}
