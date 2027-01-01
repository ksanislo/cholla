package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/registry/profile"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/translator"
	"github.com/thushan/olla/internal/adapter/translator/anthropic"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/router"
)

// endless is a body that counts how much of it was read.
type endless struct{ read int64 }

func (e *endless) Read(p []byte) (int, error) {
	e.read += int64(len(p))
	return len(p), nil
}

func (*endless) Close() error { return nil }

const roomForModels = 1 << 20

// routesWithLimits wires all routes with the real limits. A handler reads nothing, and only
// says that it was reached.
func routesWithLimits(t *testing.T) (*Application, *http.ServeMux) {
	t.Helper()
	factory, err := profile.NewFactory("../../../config/profiles")
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.Server.RateLimits = config.ServerRateLimits{}
	cfg.Server.RequestLimits.MaxBodySize = roomForModels
	cfg.Server.RootRoutes, cfg.Dashboard.Enabled = true, true
	_, adapters := security.NewSecurityServices(cfg, &mockStatsCollector{}, &mockStyledLogger{})
	t.Cleanup(adapters.Stop)

	reg := router.NewRouteRegistry(&mockStyledLogger{})
	app := &Application{Config: cfg, logger: &mockStyledLogger{}, routeRegistry: reg, profileFactory: factory}
	trans, err := anthropic.NewTranslator(&mockStyledLogger{}, config.AnthropicTranslatorConfig{})
	require.NoError(t, err)
	app.translatorRegistry = translator.NewRegistry(&mockStyledLogger{})
	app.translatorRegistry.Register("anthropic", trans)
	app.registerRoutes()
	for path, info := range reg.GetRoutes() {
		info.Handler = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
		reg.GetRoutes()[path] = info
	}
	mux := http.NewServeMux()
	reg.WireUpWithSecurityChain(mux, adapters)
	return app, mux
}

func post(h http.Handler, path string, length int64) (status int, read int64) {
	body := &endless{}
	r := httptest.NewRequest(http.MethodPost, path, http.NoBody)
	r.Body, r.ContentLength = body, length
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, body.read
}

// A route without a use for a body must not keep one in memory. Some answer without a key.
func TestRoutes_KeepNoUnusedBody(t *testing.T) {
	t.Parallel()
	app, mux := routesWithLimits(t)
	checked := 0
	for path, info := range app.routeRegistry.GetRoutes() {
		path = strings.TrimSuffix(path, "{$}")
		if info.IsProxy || info.IsTranslator && info.Method != http.MethodGet {
			continue
		}
		checked++
		if info.Refuses {
			for _, length := range []int64{-1, roomForModels} {
				status, read := post(mux, path, length)
				assert.Equal(t, http.StatusNoContent, status, "%s: its own answer", path)
				assert.Zero(t, read, path)
			}
			continue
		}
		status, read := post(mux, path, -1)
		assert.Equal(t, http.StatusRequestEntityTooLarge, status, path)
		assert.LessOrEqual(t, read, int64(3*security.UnusedBodyLimit), "%s: chunked", path)
		if !info.IsTranslator { // their chain never reads a body of a known length
			status, _ = post(mux, path, security.UnusedBodyLimit+1)
			assert.Equal(t, http.StatusRequestEntityTooLarge, status, path)
		}
		status, read = post(mux, path, security.UnusedBodyLimit)
		assert.Equal(t, http.StatusNoContent, status, path)
		assert.Zero(t, read, path)
	}
	assert.Greater(t, checked, 40, "the loop does not cover the routes")

	for _, path := range []string{"/olla/proxy/v1/chat/completions", "/v1/chat/completions", "/olla/anthropic/v1/messages"} {
		status, _ := post(mux, path, roomForModels)
		assert.Equal(t, http.StatusNoContent, status, "%s takes a large body", path)
	}
}

// Nobody gets a body read without a key, on routes for models or elsewhere.
func TestClients_KeyComesBeforeTheBody(t *testing.T) {
	t.Parallel()
	app, mux := routesWithLimits(t)
	cfg := config.DefaultConfig()
	cfg.Clients = []config.ClientConfig{{Name: "alice", Key: aliceKey}}
	clients, err := security.NewClientRegistry(cfg)
	require.NoError(t, err)
	app.SetMembers(&Members{Config: app.Config, Clients: clients})
	h := app.RequireClientKey(mux)
	for _, path := range []string{"/olla/proxy/v1/chat/completions", "/olla/ollama/api/chat", "/v1/chat/completions", "/olla/anthropic/v1/messages", "/olla/models", domain.FleetPath, "/internal/status"} {
		for _, key := range []string{"", "Bearer wrong-key-0123456789"} {
			for _, length := range []int64{-1, 1000} {
				body := &endless{}
				r := httptest.NewRequest(http.MethodPost, path, http.NoBody)
				r.Body, r.ContentLength = body, length
				r.Header.Set("Authorization", key)
				r = r.WithContext(domain.WithViaOlla(r.Context()))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				assert.Equal(t, http.StatusUnauthorized, w.Code, path)
				assert.Zero(t, body.read, path)
			}
		}
	}
}

// A calling Olla has to be able to read a refusal, for which its body is read to the end. But
// anybody can claim to be one.
func TestRefusals_ReadBodiesForModelsOnly(t *testing.T) {
	t.Parallel()
	app, mux := routesWithLimits(t)
	cfg := config.DefaultConfig()
	cfg.Clients = []config.ClientConfig{{Name: "alice", Key: aliceKey, RequestsPerMinute: 1}}
	clients, err := security.NewClientRegistry(cfg)
	require.NoError(t, err)
	app.SetMembers(&Members{Config: app.Config, Clients: clients})
	h := app.RequireClientKey(mux)
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = countedBody{r.Body, &read}
		h.ServeHTTP(w, r.WithContext(domain.WithViaOlla(r.Context())))
	}))
	t.Cleanup(srv.Close)

	const size = 100_000
	const model, listing = "/olla/proxy/v1/chat/completions", "/olla/models"
	for _, tt := range []struct {
		path, key string
		status    int
		read      int64
	}{
		{"/internal/health", "", http.StatusRequestEntityTooLarge, 0},
		{model, "", http.StatusUnauthorized, 0},
		{listing, aliceKey, http.StatusRequestEntityTooLarge, 0}, // uses up her one request
		{listing, aliceKey, http.StatusTooManyRequests, 0},
		{model, aliceKey, http.StatusTooManyRequests, size},
		{"/olla/anthropic/v1/messages", aliceKey, http.StatusTooManyRequests, size},
	} {
		read.Store(0)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+tt.path, strings.NewReader(strings.Repeat("x", size)))
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer "+tt.key)
		resp, err := srv.Client().Do(r)
		require.NoError(t, err, tt.path)
		_ = resp.Body.Close()
		assert.Equal(t, tt.status, resp.StatusCode, tt.path)
		assert.Equal(t, tt.read, read.Load(), "%s with key %q", tt.path, tt.key)
	}
}

type countedBody struct {
	io.ReadCloser
	read *atomic.Int64
}

func (c countedBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read.Add(int64(n))
	return n, err
}
