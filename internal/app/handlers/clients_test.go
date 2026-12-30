package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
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
	mux := http.NewServeMux()
	reg.WireUp(mux)
	clients, err := security.NewClientRegistry(cfg)
	require.NoError(t, err)
	return f, f.app.RequireClientKey(mux, clients)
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
		{"other meaning", `{"priority":100,"y":"urgent"}`, "", 3},
		{"zero", `{"priority":1}`, `{"priority":0}`, 0},
		{"lenient JSON", `{"x":NaN,"priority":9}`, `{"x":NaN,"priority":3}`, 3},
		{"cut short", `{"priority":9`, `{"priority":3`, 3},
		{"not an object", `[{"priority":9}]`, "", 3},
		{"empty", "", "", 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := []byte(tt.body)
			got := capBodyRank(in, "priority", tt.limit)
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
		got := capBodyRank(body, "priority", 3)
		if !json.Valid(body) || body[0] != '{' {
			return
		}
		var fields map[string]any
		if err := json.Unmarshal(got, &fields); err != nil {
			t.Fatalf("%q became %q: %v", body, got, err)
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
		{"silent", "", "", "", "low", "low", "", "2"},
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
