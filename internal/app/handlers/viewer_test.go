package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

const viewerKey = "viewer-key-0123456789"

func writeKey(t *testing.T, key string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "viewer.key")
	require.NoError(t, os.WriteFile(file, []byte(key+"\n"), 0o600))
	return file
}

func TestViewerKey(t *testing.T) {
	t.Parallel()
	for _, configured := range []bool{true, false} {
		f, _ := newClientFleet(t, true, nil)
		f.app.Config.Dashboard.Enabled = true
		f.app.Config.Dashboard.Title = "Ours"
		if configured {
			f.app.Config.Dashboard.ViewerKeyFile = writeKey(t, viewerKey)
		}
		f.app.mountDashboard()
		withHistory(f.app)
		reg := f.app.routeRegistry
		for _, path := range []string{"/internal/status", "/internal/status/endpoints", "/internal/status/models", "/internal/stats/sticky", "/internal/stats/translators", "/internal/stats/models", constants.DefaultMetricsEndpoint, "/version"} {
			reg.RegisterWithMethod(path, func(http.ResponseWriter, *http.Request) {}, path, http.MethodGet)
		}
		reg.RegisterWithMethod(placesPath, f.app.placesHandler, "places", http.MethodGet)
		mux := http.NewServeMux()
		reg.WireUp(mux)
		clients, err := security.NewClientRegistry(f.app.Config)
		require.NoError(t, err)
		f.app.SetMembers(&Members{Config: f.app.Config, Clients: clients})
		h := f.app.RequireClientKey(mux)

		// As nginx in a container passes a visitor on, from an address that the policy lets in.
		proxied := func(r *http.Request) {
			r.RemoteAddr, r.Host = "127.0.0.1:5000", "models.example"
			r.Header.Set("X-Forwarded-For", "203.0.113.9")
		}
		get := func(method, path, client string, viewer ...string) *httptest.ResponseRecorder {
			return sendAs(h, method, path, client, chatBody("mistral-small3.2"), proxied, func(r *http.Request) {
				r.Header[constants.HeaderXOllaViewerKey] = viewer
			})
		}

		dashboardPaths := []string{
			"/", "/internal/ui/", "/internal/ui/settings.json", "/internal/status", "/internal/status/endpoints", "/internal/status/models",
			"/internal/stats/queue", "/internal/stats/requests", historyPath, "/internal/stats/sticky", "/internal/stats/translators", "/internal/process", placesPath,
		}
		for _, path := range dashboardPaths {
			w := get("GET", path, "", viewerKey)
			switch {
			case !configured:
				assert.Equal(t, 401, w.Code, path)
			case path == "/", path == "/internal/ui/":
				// 503 from a build without the page, which is past the check all the same.
				assert.Contains(t, []int{200, 503}, w.Code, path)
			default:
				assert.Equal(t, 200, w.Code, path)
			}
			assert.Contains(t, []int{401, 403}, get("GET", path, "").Code, "no key: %s", path)
			for _, bad := range [][]string{{""}, {"wrong"}, {viewerKey + "x"}, {viewerKey, viewerKey}, {aliceKey}} {
				assert.Equal(t, 401, get("GET", path, "", bad...).Code, "%s %q", path, bad)
			}
			assert.Contains(t, []int{401, 403}, get("POST", path, "", viewerKey).Code, "write: %s", path)
			assert.Contains(t, []int{401, 403}, sendAs(h, "GET", path, viewerKey, "", proxied).Code, "as a client's key: %s", path)
		}
		if !configured {
			continue
		}
		assert.JSONEq(t, `{"title":"Ours","links":[]}`, get("GET", "/internal/ui/settings.json", "", viewerKey).Body.String())
		assert.Equal(t, 403, sendAs(h, "GET", "/internal/ui/settings.json", aliceKey, "", proxied).Code, "links are not for clients")
		w := sendAs(h, "GET", "/internal/status", "", "", proxied, func(r *http.Request) {
			r.Header.Set(constants.HeaderXOllaViewerKey, viewerKey)
			r.Header.Set("Origin", "https://evil.test")
		})
		assert.Equal(t, 403, w.Code, "another site's script")

		for _, path := range []string{
			"/olla/proxy/v1/chat/completions", "/olla/ollama/v1/chat/completions", "/olla/anthropic/v1/messages", "/olla/proxy/v1/models", "/olla/models",
			"/internal/stats/models", constants.DefaultMetricsEndpoint, "/version", "/nothing", "/internal/ui/../../olla/models",
		} {
			for _, method := range []string{"GET", "POST"} {
				assert.Equal(t, 403, get(method, path, "", viewerKey).Code, "%s %s", method, path)
				assert.Equal(t, 403, get(method, path, aliceKey, viewerKey).Code, "with a client's key too: %s %s", method, path)
				assert.Equal(t, 401, sendAs(h, method, path, viewerKey, "").Code, "as a client's key: %s %s", method, path)
			}
		}
		for _, b := range f.providers {
			assert.Empty(t, b.recorded(), "%s must not be used", b.name)
		}
	}
}

func TestViewerKey_BadFilesStopTheStart(t *testing.T) {
	t.Parallel()
	for want, file := range map[string]string{
		"viewer_key_file":     filepath.Join(t.TempDir(), "missing"),
		"at least":            writeKey(t, "short"),
		"empty":               writeKey(t, ""),
		`same as client "bob`: writeKey(t, bobKey),
		"printable":           writeKey(t, "two words in this key"),
	} {
		f, _ := newClientFleet(t, true, nil)
		cfg := *f.app.Config
		cfg.Dashboard = config.DashboardConfig{Enabled: true, ViewerKeyFile: file}
		_, err := security.NewClientRegistry(&cfg)
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), bobKey)
	}
}
