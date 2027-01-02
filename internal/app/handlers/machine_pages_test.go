package handlers

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const machineToken = "token-of-the-machine-0123456789"

// machineHost is a host with a page, which notes what it was asked.
type machineHost struct {
	*httptest.Server
	seen  []*http.Request
	texts []string
	next  chan struct{}
	mu    sync.Mutex
}

func newMachineHost(t *testing.T) *machineHost {
	t.Helper()
	h := &machineHost{next: make(chan struct{})}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.seen, h.texts = append(h.seen, r), append(h.texts, string(body))
		h.mu.Unlock()
		w.Header().Set("Set-Cookie", "host=1")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Service-Worker-Allowed", "/")
		switch r.URL.Path {
		case "/base/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("ETag", `"1"`)
			_, _ = io.WriteString(w, `<!doctype html><html><head lang="en"><script>first()</script></head><body></body></html>`)
		case "/base/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{"data: one\n", "data: two\n"} {
				_, _ = io.WriteString(w, part)
				_ = http.NewResponseController(w).Flush()
				<-h.next
			}
		case "/base/moved":
			http.Redirect(w, r, "/internal/status", http.StatusFound)
		case "/base/locked":
			w.Header().Set("WWW-Authenticate", "Basic")
			w.WriteHeader(http.StatusUnauthorized)
		case "/base/early":
			w.Header().Set("Link", "</x>; rel=preload")
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusOK)
		case "/base/switch":
			w.Header().Set("Upgrade", "other")
			w.Header().Set("Connection", "Upgrade")
			w.WriteHeader(http.StatusSwitchingProtocols)
		case "/base/refused":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"why"}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"at":"`+r.URL.RequestURI()+`"}`)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *machineHost) requests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.seen)
}

func (h *machineHost) last() (*http.Request, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen[len(h.seen)-1], h.texts[len(h.texts)-1]
}

// machineServer has a page for "card box" and what has none.
func machineServer(t *testing.T, host string, change func(*config.DashboardConfig)) http.Handler {
	h, _ := machineApp(t, host, change)
	return h
}

func machineApp(t *testing.T, host string, change func(*config.DashboardConfig)) (http.Handler, *Application) {
	t.Helper()
	dash := enabledDashboardCfg(t)
	dash.ViewerKeyFile = writeKey(t, viewerKey)
	if change != nil {
		change(&dash)
	}
	clients := []config.ClientConfig{{Name: "alice", Key: aliceKey}}
	app, reg := applicationWithStaticRouteTable(t, config.DashboardConfig{})
	app.Config = &config.Config{Dashboard: dash, Clients: clients}
	app.Config.Server.RequestLimits.MaxBodySize = 1000
	at, err := url.Parse(host + "/base")
	require.NoError(t, err)
	endpoint := func(name, kind string) *domain.Endpoint {
		return &domain.Endpoint{
			Name: name, Type: kind, URL: at, URLString: at.String(), Headers: map[string]string{"X-Fixed": "yes"},
			AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer " + machineToken,
		}
	}
	peer := endpoint("linked", constants.ProviderTypeSaguaro)
	peer.Peer = true
	keyless := endpoint("keyless", constants.ProviderTypeSaguaro)
	keyless.AuthHeaderName, keyless.AuthHeaderValue = "", ""
	gone := endpoint("gone", constants.ProviderTypeSaguaro)
	gone.URL = &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	app.repository = &mockStatusEndpointRepository{endpoints: []*domain.Endpoint{
		endpoint("card box", constants.ProviderTypeSaguaro), endpoint("ünit?", constants.ProviderTypeSaguaro), peer, gone, keyless,
		endpoint("other", constants.ProviderTypeVLLM), endpoint("olla", constants.ProviderTypeSaguaro), endpoint("v1", constants.ProviderTypeSaguaro),
		endpoint("a/b", constants.ProviderTypeSaguaro), endpoint("..", constants.ProviderTypeSaguaro),
		endpoint("twice", constants.ProviderTypeSaguaro), endpoint("twice", constants.ProviderTypeSaguaro),
	}}
	app.mountDashboard()
	mux := http.NewServeMux()
	reg.WireUp(mux)
	known, err := security.NewClientRegistry(app.Config)
	require.NoError(t, err)
	app.SetMembers(&Members{Config: app.Config, Clients: known})
	return app.RequireClientKey(mux), app
}

func askMachine(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr, r.Host = "127.0.0.1:5000", "127.0.0.1:8080"
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "Host" {
			r.Host = headers[i+1]
			continue
		}
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestMachinePage(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	h := machineServer(t, host.URL, nil)
	own := []string{"Origin", "http://127.0.0.1:8080"}

	w := askMachine(h, "GET", "/card%20box/?q=hi", "", "If-None-Match", `"1"`)
	require.Equal(t, 200, w.Code)
	page := w.Body.String()
	assert.Less(t, strings.Index(page, `const own = "machine/card%20box/"`), strings.Index(page, "first()"), "the storage is divided before the page uses it")
	assert.True(t, strings.HasPrefix(page, `<!doctype html><html><head lang="en"><script>`), page[:60])
	assert.Empty(t, w.Header().Get("Etag"), "it is not the host's file any more")
	r, _ := host.last()
	assert.Equal(t, "/base/?q=hi", r.URL.RequestURI())
	assert.Empty(t, r.Header.Get("If-None-Match"))
	assert.Equal(t, 200, askMachine(h, "GET", "/%C3%BCnit%3F/", "").Code)

	w = askMachine(h, "GET", "/card%20box?q=1", "")
	assert.Equal(t, 307, w.Code)
	assert.Equal(t, "./card%20box/?q=1", w.Header().Get("Location"))

	w = askMachine(h, "POST", "/card%20box/models/load?x=1", `{"model":"m"}`, append(own,
		"Content-Type", "application/json", "Authorization", "Bearer typed-for-another", "X-Api-Key", "typed", "Cookie", "login=1",
		"X-Saguaro-Priority", "9", "X-Saguaro-Rank", "9")...)
	require.Equal(t, 200, w.Code, w.Body)
	r, text := host.last()
	assert.JSONEq(t, `{"model":"m"}`, text)
	assert.Equal(t, "/base/models/load?x=1", r.URL.RequestURI())
	assert.Equal(t, "Bearer "+machineToken, r.Header.Get("Authorization"))
	assert.Equal(t, "yes", r.Header.Get("X-Fixed"))
	for _, name := range []string{"X-Api-Key", "Cookie", "Origin", "Referer", "X-Saguaro-Priority", "X-Saguaro-Rank", "X-Forwarded-For", constants.HeaderXOllaViewerKey} {
		assert.Empty(t, r.Header.Values(name), name)
	}
	for _, name := range []string{"Set-Cookie", "Access-Control-Allow-Origin", "Service-Worker-Allowed"} {
		assert.Empty(t, w.Header().Values(name), name)
	}
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))

	w = askMachine(h, "POST", "/card%20box/refused", "", own...)
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "why", "the host's own refusals are for the page")
	assert.Equal(t, 413, askMachine(h, "POST", "/card%20box/x", strings.Repeat("x", 2000), own...).Code)

	for path, want := range map[string]string{"/card%20box/moved": "redirect", "/card%20box/locked": "refuses the key", "/keyless/locked": "has no auth", "/card%20box/switch": "cannot be used", "/gone/health": "cannot be reached"} {
		w = askMachine(h, "POST", path, "", own...)
		assert.Equal(t, 502, w.Code, path)
		assert.Contains(t, w.Body.String(), want)
		assert.Empty(t, w.Header().Get("Location"))
		assert.Empty(t, w.Header().Get("WWW-Authenticate"))
	}
	w = askMachine(h, "GET", "/gone/", "")
	assert.Equal(t, 502, w.Code)
	assert.Contains(t, w.Body.String(), "cannot be reached")
	assert.NotContains(t, w.Body.String(), "127.0.0.1", "the address is not for the visitor")
}

func TestMachinePage_Names(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	h := machineServer(t, host.URL, nil)
	for _, path := range []string{
		"/nothing/", "/linked/", "/other/", "/olla/", "/v1/", "/a/b/", "/a%2Fb/", "/%2e%2e/", "/twice/", "/Card%20box/", "/%6flla/",
		"/card%20box/..%2f..%2finternal", "/card%20box/%2e%2e/x", "/card%20box/web%2fapp.js", `/card%20box/a%5cb`, "/card%20box/a%00", "/card%20box/a;b",
	} {
		w := askMachine(h, "GET", path, "", "Referer", "http://127.0.0.1:8080/")
		assert.Contains(t, []int{307, 401, 404}, w.Code, path)
	}
	assert.Zero(t, host.requests(), "none of them reaches a host")
}

func TestMachinePage_WhoMayOpenIt(t *testing.T) {
	t.Parallel()
	none := func(way func(*config.DashboardConfig) *string) func(*config.DashboardConfig) {
		return func(c *config.DashboardConfig) { *way(c) = "none" }
	}
	viewer := []string{constants.HeaderXOllaViewerKey, viewerKey, "X-Forwarded-For", "203.0.113.9", "Host", "models.example"}
	for _, tt := range []struct {
		name    string
		change  func(*config.DashboardConfig)
		headers []string
		want    int
	}{
		{"where the dashboard is allowed", nil, nil, 200},
		{"with a key typed into the page", nil, []string{"Authorization", "Bearer typed"}, 200},
		{"through a login", nil, viewer, 200},
		{"through a proxy without one", nil, []string{"X-Forwarded-For", "203.0.113.9"}, 401},
		{"with a client's key through a proxy", nil, []string{"X-Forwarded-For", "203.0.113.9", "Authorization", "Bearer " + aliceKey}, 404},
		{"with a wrong viewer key", nil, []string{constants.HeaderXOllaViewerKey, "wrong"}, 401},
		{"by a name that leads here by deceit", nil, []string{"Host", "evil.example"}, 401},
		{"from another gateway", nil, []string{"Via", "1.1 olla"}, 401},
		{"without a dashboard", func(c *config.DashboardConfig) { c.Enabled = false }, nil, 401},
		{"not by address", none(func(c *config.DashboardConfig) *string { return &c.MachinePages.Addresses }), nil, 401},
		{"only by address", none(func(c *config.DashboardConfig) *string { return &c.MachinePages.Addresses }), viewer, 200},
		{"not through a login", none(func(c *config.DashboardConfig) *string { return &c.MachinePages.ViewerKey }), viewer, 403},
		{"only not through a login", none(func(c *config.DashboardConfig) *string { return &c.MachinePages.ViewerKey }), nil, 200},
	} {
		host := newMachineHost(t)
		h := machineServer(t, host.URL, tt.change)
		assert.Equal(t, tt.want, askMachine(h, "GET", "/card%20box/", "", tt.headers...).Code, tt.name)
		if tt.want != 200 {
			assert.Equal(t, tt.want, askMachine(h, "GET", "/nothing/", "", tt.headers...).Code, "%s: as for no machine", tt.name)
			askMachine(h, "POST", "/card%20box/models/load", "", append(tt.headers, "Origin", "http://127.0.0.1:8080")...)
			assert.Zero(t, host.requests(), tt.name)
		}
	}
}

func TestMachinePage_OtherSites(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	h := machineServer(t, host.URL, nil)
	for _, tt := range []struct {
		method, path string
		headers      []string
		want         int
	}{
		{"GET", "", []string{"Sec-Fetch-Site", "cross-site", "Referer", "http://evil.example/"}, 200}, // a link
		{"GET", "metrics", []string{"Referer", "http://127.0.0.1:8080/card%20box/"}, 200},
		{"GET", "metrics", []string{"Sec-Fetch-Site", "same-origin"}, 200},
		{"GET", "metrics", nil, 403},
		{"GET", "metrics", []string{"Referer", "http://evil.example/127.0.0.1:8080/"}, 403},
		{"GET", "metrics", []string{"Sec-Fetch-Site", "cross-site", "Referer", "http://127.0.0.1:8080/"}, 403},
		{"GET", "metrics", []string{"Sec-Fetch-Site", "same-site"}, 403},
		{"POST", "", nil, 403},
		{"POST", "models/load", nil, 403},
		{"POST", "models/load", []string{"Referer", "http://127.0.0.1:8080/"}, 403}, // browsers send an Origin with it
		{"POST", "models/load", []string{"Origin", "null"}, 403},
		{"POST", "models/load", []string{"Origin", "http://127.0.0.1:9090"}, 403},
		{"POST", "models/load", []string{"Sec-Fetch-Site", "none"}, 403},
		{"POST", "models/load", []string{"Origin", "http://127.0.0.1:8080"}, 200},
		{"DELETE", "x", []string{"Sec-Fetch-Site", "same-origin"}, 200},
	} {
		before := host.requests()
		got := askMachine(h, tt.method, "/card%20box/"+tt.path, "", tt.headers...).Code
		assert.Equal(t, tt.want, got, "%s %s %q", tt.method, tt.path, tt.headers)
		assert.Equal(t, tt.want == 200, host.requests() > before, "%s %s %q", tt.method, tt.path, tt.headers)
	}
}

func TestMachinePage_StreamsAsItComes(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	srv := httptest.NewUnstartedServer(machineServer(t, host.URL, nil))
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/card%20box/stream", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", srv.URL)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)
	line, err := lines.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "data: one\n", line, "before the host has sent the rest")
	time.Sleep(400 * time.Millisecond) // longer than the server lets others take
	close(host.next)
	line, err = lines.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "data: two\n", line)
}

func TestMachinePage_NothingAheadOfTheAnswer(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	srv := httptest.NewServer(machineServer(t, host.URL, nil))
	defer srv.Close()
	early := 0
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(int, textproto.MIMEHeader) error { early++; return nil }})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/card%20box/early", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Referer", srv.URL)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Zero(t, early)
	assert.Empty(t, resp.Header.Get("Link"))
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	assert.Equal(t, "same-origin", resp.Header.Get("Referrer-Policy"))
}

func TestMachinePage_StopsAtOnce(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	defer close(host.next)
	h, app := machineApp(t, host.URL, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// A stream that goes on, and an upload that never ends.
	started := make(chan struct{})
	ended := make(chan error, 2)
	endless, more := io.Pipe()
	defer more.Close()
	for path, body := range map[string]io.Reader{"stream": http.NoBody, "upload": endless} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/card%20box/"+path, body)
		require.NoError(t, err)
		req.Header.Set("Origin", srv.URL)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if path == "stream" && err == nil {
				_, _ = bufio.NewReader(resp.Body).ReadString('\n')
				close(started)
			}
			if err == nil {
				_, err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
			ended <- err
		}()
	}
	_, err := io.WriteString(more, "a part")
	require.NoError(t, err)
	<-started

	app.EndMachinePages()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, srv.Config.Shutdown(ctx), "nothing keeps the program from stopping")
	// The client here may wait for the rest of its upload even after the connection has gone.
	require.NoError(t, more.Close())
	<-ended
	<-ended
}
