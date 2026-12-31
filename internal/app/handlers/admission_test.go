package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// fullProxy refuses every request for want of a place.
type fullProxy struct {
	ctx       context.Context
	endpoints [][]*domain.Endpoint
	noWait    []bool
	authCapturingProxyService
}

func (p *fullProxy) ProxyRequestToEndpoints(ctx context.Context, _ http.ResponseWriter, _ *http.Request, endpoints []*domain.Endpoint, stats *ports.RequestStats, _ logger.StyledLogger) error {
	p.ctx = ctx
	p.endpoints = append(p.endpoints, endpoints)
	p.noWait = append(p.noWait, domain.TicketFrom(ctx).NoWait)
	stats.QueueMs = 1500
	return &domain.AdmissionError{Reason: "every host is busy", Status: http.StatusServiceUnavailable, RetryAfter: 1500 * time.Millisecond, Waited: 1500 * time.Millisecond}
}

func TestAdmissionRefusals(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, func(cfg *config.Config) {
		cfg.Proxy.Queue.Enabled, cfg.Proxy.LoadBalancer = true, "priority"
	})
	proxy := &fullProxy{}
	f.app.proxyService = proxy
	for path, format := range map[string]string{
		"/olla/proxy/v1/chat/completions":  "error.message",
		"/olla/ollama/v1/chat/completions": "error.message",
		"/olla/ollama/api/chat":            "error",
		"/olla/anthropic/v1/messages":      "error.message",
	} {
		w := sendAs(h, http.MethodPost, path, aliceKey, chatBody("mistral-small3.2"), func(r *http.Request) { r.Header.Set("X-Priority-Rank", "2") })
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, path)
		assert.Equal(t, "2", w.Header().Get("Retry-After"), path)
		assert.Equal(t, "1500ms", w.Header().Get(constants.HeaderXOllaQueueTime), path)
		assert.Contains(t, gjson.Get(w.Body.String(), format).String(), "every host is busy", "%s: %s", path, w.Body)
		assert.Equal(t, path == "/olla/anthropic/v1/messages", gjson.Get(w.Body.String(), "type").String() == "error", path)

		rank, ok := constants.GetRequestRank(proxy.ctx)
		assert.True(t, ok && rank.Rank == 2 && rank.Band == "", "%s: rank %+v decides about places, not about bands", path, rank)
		assert.Empty(t, w.Header().Get(constants.HeaderXOllaRank))
	}
	assert.NotEmpty(t, f.logs.recordsFor(t, "Request rejected"))
}

func TestAdmission_AnthropicWaitsForAll(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, func(cfg *config.Config) {
		cfg.Proxy.Queue.Enabled, cfg.Proxy.LoadBalancer = true, "priority"
		// Of the two hosts of the alias, only one speaks Anthropic's API.
		cfg.Clients[0].Keychain["lmstudio-1"] = config.KeychainEntry{Shared: true}
	})
	proxy := &fullProxy{}
	f.app.proxyService = proxy
	w := sendAs(h, http.MethodPost, "/olla/anthropic/v1/messages", aliceKey, chatBody(aliasFleetChat))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body)
	last := len(proxy.endpoints) - 1
	require.GreaterOrEqual(t, last, 0)
	assert.Len(t, proxy.endpoints[last], 2)
	assert.False(t, proxy.noWait[last])
	for i := range last {
		assert.True(t, proxy.noWait[i], "waiting on some would leave out the others")
	}
}

func TestEndpointsToWaitFor(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, func(cfg *config.Config) {
		cfg.Proxy.Queue.Enabled, cfg.Proxy.LoadBalancer = true, "priority"
	})
	hold := []domain.Hold(nil)
	open := &domain.Endpoint{Name: "open", Status: domain.StatusHealthy}
	held := &domain.Endpoint{Name: "held", Status: domain.StatusHealthy, Availability: domain.NewAvailability(func() []domain.Hold { return hold }, false, 0)}
	hold = []domain.Hold{{}}
	down := &domain.Endpoint{Name: "down", Status: domain.StatusOffline}
	picky := &domain.Endpoint{Name: "picky", Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, true, time.Minute)}
	picky.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"other"}})

	ask := func(ctx context.Context, path string, endpoints ...*domain.Endpoint) int {
		pr := &proxyRequest{method: http.MethodPost, targetPath: path, model: "m", stats: &ports.RequestStats{}}
		return len(f.app.endpointsToWaitFor(ctx, pr, func(ctx context.Context) ([]*domain.Endpoint, error) {
			assert.True(t, domain.IncludesUnavailable(ctx) && domain.IncludesPaused(ctx))
			return endpoints, nil
		}))
	}
	const chat = "/v1/chat/completions"
	assert.Equal(t, 3, ask(t.Context(), chat, open, held, down))
	assert.Equal(t, 1, ask(t.Context(), chat, held), "a hold ends")
	assert.Zero(t, ask(t.Context(), chat, down), "it may be down for days")
	assert.Zero(t, ask(t.Context(), chat, picky, down), "it will not load the model")
	assert.Zero(t, ask(t.Context(), "/v1/embeddings", open))
	assert.Zero(t, ask(domain.WithViaOlla(t.Context()), chat, open), "the other Olla waits")
	asked := domain.WithPeerWait(domain.WithViaOlla(t.Context()), domain.PeerWait{ID: "x", Longest: time.Minute})
	assert.Equal(t, 1, ask(asked, chat, open), "unless it asks for the wait here")
	f.app.Config.Proxy.Queue.Enabled = false
	assert.Zero(t, ask(t.Context(), chat, open))
	assert.Zero(t, ask(asked, chat, open))
}

func TestSetQueueHeaders_KeepsTurn(t *testing.T) {
	t.Parallel()
	for mark, want := range map[string]string{"true": constants.UnservedWaiting, "": ""} {
		w := httptest.NewRecorder()
		if mark != "" {
			w.Header().Set(constants.HeaderXOllaUnserved, mark)
		}
		setQueueHeaders(w, &domain.AdmissionError{KeepsTurn: true})
		assert.Equal(t, want, w.Header().Get(constants.HeaderXOllaUnserved), "without the mark a host may have run it")
	}
}

func TestQueueStats(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, nil)
	w := sendAs(h, http.MethodGet, "/internal/stats/queue", aliceKey, "")
	assert.JSONEq(t, `{"enabled":false,"waiting":0,"queued_bytes":0,"clients":[],"endpoints":[],"refused":0,"given_up":0}`, w.Body.String(),
		"no since, as nothing counts")

	f.app.SetAdmissionStatsFn(func(_ context.Context, client *domain.Client) (domain.AdmissionStats, bool) {
		return domain.AdmissionStats{Enabled: true, Clients: []domain.ClientLoad{{Name: client.Name}}}, true
	})
	w = sendAs(h, http.MethodGet, "/internal/stats/queue", aliceKey, "")
	assert.Equal(t, "alice", gjson.Get(w.Body.String(), "clients.0.name").String())
}

func TestListedAliases(t *testing.T) {
	t.Parallel()
	_, h := newClientFleet(t, true, func(cfg *config.Config) {
		cfg.ModelAliases = map[string][]string{
			aliasOllamaChat: {ollamaTarget}, aliasFleetChat: {ollamaTarget, lmStudioTarget}, "gone": {"no-such-model"},
		}
	})
	list := func(path, key string) (aliases []string, body string) {
		w := sendAs(h, http.MethodGet, path, key, "")
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
		for _, id := range gjson.Get(w.Body.String(), "data.#.id").Array() {
			if s := id.String(); s == aliasOllamaChat || s == aliasFleetChat || s == "gone" {
				aliases = append(aliases, s)
			}
		}
		return aliases, w.Body.String()
	}
	both := []string{aliasFleetChat, aliasOllamaChat}
	for _, tt := range []struct {
		path, key string
		want      []string
	}{
		{"/olla/proxy/v1/models", aliceKey, both},
		{"/olla/proxy/v1/models", bobKey, []string{aliasFleetChat}},
		{"/olla/ollama/v1/models", aliceKey, both},
		{"/olla/vllm/v1/models", aliceKey, nil},
		{"/olla/anthropic/v1/models", aliceKey, both},
		{"/olla/anthropic/v1/models", bobKey, []string{aliasFleetChat}}, // not alice's from the cache
		{"/olla/models", aliceKey, nil},
	} {
		got, body := list(tt.path, tt.key)
		assert.Equal(t, tt.want, got, "%s: %s", tt.path, body)
	}

	// An Olla that lists this one as a plain OpenAI backend must not register them.
	factory, err := profile.NewFactory("../../../config/profiles")
	require.NoError(t, err)
	openai, err := factory.GetProfile(domain.ProfileOpenAICompatible)
	require.NoError(t, err)
	_, body := list("/olla/proxy/v1/models", aliceKey)
	models, err := openai.ParseModelsResponse([]byte(body))
	require.NoError(t, err)
	names, _ := json.Marshal(models)
	assert.NotEmpty(t, models)
	assert.NotContains(t, string(names), aliasFleetChat)
}
