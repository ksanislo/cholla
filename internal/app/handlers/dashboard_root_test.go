package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/config"
)

// rootServer serves all routes, with a page that says which path it was asked for.
func rootServer(t *testing.T, enabled bool, clients []config.ClientConfig) http.Handler {
	t.Helper()
	dash := enabledDashboardCfg(t)
	dash.Enabled = enabled
	app, reg := applicationWithStaticRouteTable(t, config.DashboardConfig{})
	app.Config = &config.Config{Dashboard: dash, Clients: clients}
	dashboard.RegisterRoutes(reg, dash, app.logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("page " + r.URL.Path))
	}), nil)
	mux := http.NewServeMux()
	reg.WireUp(mux)
	known, err := security.NewClientRegistry(app.Config)
	require.NoError(t, err)
	app.SetMembers(&Members{Config: app.Config, Clients: known})
	return app.RequireClientKey(mux)
}

func TestDashboardAtRoot(t *testing.T) {
	t.Parallel()
	someone := []config.ClientConfig{{Name: "alice", Key: aliceKey}}
	from := func(addr, host string) func(*http.Request) {
		return func(r *http.Request) { r.RemoteAddr, r.Host = addr, host }
	}
	with := func(name, value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(name, value) }
	}
	here := from("127.0.0.1:5000", "127.0.0.1:8080")
	for _, tt := range []struct {
		name   string
		method string
		key    string
		change []func(*http.Request)
		page   bool
	}{
		{"where the page is allowed", http.MethodGet, "", []func(*http.Request){here}, true},
		{"by name", http.MethodGet, "", []func(*http.Request){from("127.0.0.1:5000", "localhost:8080")}, true},
		{"only the head", http.MethodHead, "", []func(*http.Request){here}, true},
		{"from elsewhere", http.MethodGet, "", []func(*http.Request){from("203.0.113.9:5000", "127.0.0.1:8080")}, false},
		{"by another name", http.MethodGet, "", []func(*http.Request){from("127.0.0.1:5000", "evil.example")}, false},
		{"through a proxy", http.MethodGet, "", []func(*http.Request){here, with("X-Forwarded-For", "203.0.113.9")}, false},
		{"another site's script", http.MethodGet, "", []func(*http.Request){here, with("Origin", "https://evil.example")}, false},
		{"a program with a key", http.MethodGet, aliceKey, []func(*http.Request){here}, false},
		{"a program with a wrong key", http.MethodGet, "wrong", []func(*http.Request){here}, false},
		{"writing", http.MethodPost, "", []func(*http.Request){here}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for what, clients := range map[string][]config.ClientConfig{"no clients": nil, "clients": someone} {
				ask := func(enabled bool) *httptest.ResponseRecorder {
					return sendAs(rootServer(t, enabled, clients), tt.method, "/", tt.key, "", tt.change...)
				}
				got, before := ask(true), ask(false)
				assert.Contains(t, []int{401, 404}, before.Code, "%s: a dashboard that is off is not there", what)
				if tt.page {
					assert.Equal(t, 200, got.Code, what)
					assert.Equal(t, "page /internal/ui/", got.Body.String(), what)
					continue
				}
				assert.Equal(t, before.Code, got.Code, what)
				assert.Equal(t, before.Body.String(), got.Body.String(), what)
				for _, header := range []string{"Content-Type", "Www-Authenticate", "Content-Security-Policy"} {
					assert.Equal(t, before.Header().Get(header), got.Header().Get(header), "%s: %s", what, header)
				}
			}
		})
	}
}

// What lies below the root is not the page's, whoever asks.
func TestDashboardAtRoot_NothingBelow(t *testing.T) {
	t.Parallel()
	here := func(r *http.Request) { r.RemoteAddr, r.Host = "127.0.0.1:5000", "localhost" }
	for _, path := range []string{"/index.html", "/settings.json", "/assets/x.js", "/v1/models", "/health", "/nothing"} {
		assert.Equal(t, 404, sendAs(rootServer(t, true, nil), http.MethodGet, path, "", "", here).Code, path)
		assert.Equal(t, 401, sendAs(rootServer(t, true, []config.ClientConfig{{Name: "alice", Key: aliceKey}}), http.MethodGet, path, "", "", here).Code, path)
	}
}
