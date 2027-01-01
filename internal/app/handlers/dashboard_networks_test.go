package handlers

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/handlers/dashboard"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	houseClient = `
  - {name: house, trusted_networks: [192.168.7.0/24, "fd00:7::/64"], accept_wrong_key: true}`
	keyedClient = `
  - {name: alice, key: alice-key-0123456789}`
)

type networkSite struct {
	t   *testing.T
	app *Application
	h   http.Handler
}

// newNetworkSite serves the dashboard, its data and the page of the machine "card" with a config
// as somebody would write it.
func newNetworkSite(t *testing.T, host, clients, dash string) *networkSite {
	t.Helper()
	cfg := parsedSite(t, clients, dash)
	app, reg := applicationWithStaticRouteTable(t, config.DashboardConfig{})
	app.Config = cfg
	cfg.Dashboard.LetsIn = app.letsIn
	at, err := url.Parse(host + "/base")
	require.NoError(t, err)
	app.repository = &mockStatusEndpointRepository{endpoints: []*domain.Endpoint{{Name: "card", Type: constants.ProviderTypeSaguaro, URL: at, URLString: at.String()}}}
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("page")) })
	dashboard.RegisterRoutes(reg, cfg.Dashboard, app.logger, page, nil)
	reg.RegisterWithMethod("/internal/process", page, "process", http.MethodGet)
	app.machines = newMachinePages(app)
	mux := http.NewServeMux()
	reg.WireUp(mux)
	s := &networkSite{t: t, app: app, h: app.RequireClientKey(mux)}
	s.setClients(clients)
	return s
}

func parsedSite(t *testing.T, clients, dash string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("clients:"+clients+"\ndashboard: {"+dash+"}\n"), "test.yaml")
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	return cfg
}

func (s *networkSite) setClients(clients string) {
	s.t.Helper()
	cfg := parsedSite(s.t, clients, "")
	cfg.Dashboard.ViewerKeyFile = s.app.Config.Dashboard.ViewerKeyFile
	known, err := security.NewClientRegistry(cfg)
	require.NoError(s.t, err)
	s.app.SetMembers(&Members{Config: s.app.Config, Clients: known})
}

// opens reports for each part of the dashboard whether a visitor gets it.
func (s *networkSite) opens(addr, host string, change ...func(*http.Request)) map[string]bool {
	got := make(map[string]bool)
	for what, path := range map[string]string{"root": "/", "page": "/internal/ui/", "data": "/internal/process", "machine": "/card/"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr, r.Host = addr, host
		for _, c := range change {
			c(r)
		}
		w := httptest.NewRecorder()
		s.h.ServeHTTP(w, r)
		got[what] = w.Code == http.StatusOK
	}
	return got
}

var (
	everyPart = map[string]bool{"root": true, "page": true, "data": true, "machine": true}
	noPart    = map[string]bool{"root": false, "page": false, "data": false, "machine": false}
)

// Whoever may use the gateway without a key may open the page too, and nobody else.
func TestDashboardForNetworks(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	const inside, ip = "192.168.7.20:5000", "192.168.7.1:8080"
	viewer := "viewer_key_file: " + writeKey(t, viewerKey)
	header := func(name, value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(name, value) }
	}
	for _, tt := range []struct {
		name, clients, dash, addr, host string
		change                          []func(*http.Request)
		want                            map[string]bool
	}{
		{"the network", houseClient, "", inside, ip, nil, everyPart},
		{"by IPv6", houseClient, "", "[fd00:7::5]:5000", "[fd00:7::1]:8080", nil, everyPart},
		{"this machine still", houseClient, "", "127.0.0.1:5000", "localhost:8080", nil, everyPart},
		{"another network", houseClient, "", "192.168.8.20:5000", ip, nil, noPart},
		{"only a client with a key", keyedClient, "", inside, ip, nil, noPart},
		{"both, from elsewhere", houseClient + keyedClient, "", "192.168.8.20:5000", ip, nil, noPart},
		{"written networks count alone", houseClient, "access_policy: {allowed_cidrs: [10.0.0.0/8]}", inside, ip, nil, noPart},
		{"and lets in whom it names", houseClient, "access_policy: {allowed_cidrs: [10.0.0.0/8]}", "10.1.1.1:5000", ip, nil, everyPart},
		{"a policy with only names says nothing about networks", houseClient, "access_policy: {allowed_hosts: [house.example]}", inside, ip, nil, everyPart},
		{"which lets in by the name", houseClient, "access_policy: {allowed_hosts: [house.example]}", inside, "house.example:8080", nil, everyPart},
		{"but by no other", houseClient, "access_policy: {allowed_hosts: [house.example]}", inside, "evil.example", nil, noPart},
		{"nor from elsewhere", houseClient, "access_policy: {allowed_hosts: [house.example]}", "192.168.8.20:5000", ip, nil, noPart},
		{"nor with a viewer key set", houseClient, viewer + ", access_policy: {allowed_hosts: [house.example]}", inside, ip, nil, noPart},
		{"a viewer key and written networks", houseClient, viewer + ", access_policy: {allowed_cidrs: [192.168.7.0/24]}", inside, ip, nil, everyPart},
		{"another name for this address", houseClient, "", inside, "evil.example", nil, noPart},
		{"with a viewer key set", houseClient, viewer, inside, ip, nil, noPart},
		{"through a proxy", houseClient, "", inside, ip, []func(*http.Request){header("X-Forwarded-For", "203.0.113.9")}, noPart},
		{"through a proxy, said to be from the network", houseClient, "", "192.168.8.20:5000", ip, []func(*http.Request){header("X-Forwarded-For", "192.168.7.20")}, noPart},
		{"through one that only tells the protocol", houseClient, "", inside, ip, []func(*http.Request){header("X-Forwarded-Proto", "https")}, noPart},
		{"without the machines", houseClient, "machine_pages: {addresses: none}", inside, ip, nil, map[string]bool{"root": true, "page": true, "data": true, "machine": false}},
		{"switched off", houseClient, "enabled: false", inside, ip, nil, noPart},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, newNetworkSite(t, host.URL, tt.clients, tt.dash).opens(tt.addr, tt.host, tt.change...))
		})
	}

	t.Run("other sites and programs with a key", func(t *testing.T) {
		t.Parallel()
		s := newNetworkSite(t, host.URL, houseClient, "")
		for name, change := range map[string]func(*http.Request){
			"script": header("Origin", "http://evil.example"), "image": header("Sec-Fetch-Site", "cross-site"), "unknown key": header("Authorization", "Bearer no-key"),
		} {
			assert.False(t, s.opens(inside, ip, change)["data"], name)
		}
		r := httptest.NewRequest(http.MethodPost, "/card/models/load", strings.NewReader("{}"))
		r.RemoteAddr, r.Host = inside, ip
		r.Header.Set("Origin", "http://evil.example")
		w := httptest.NewRecorder()
		s.h.ServeHTTP(w, r)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
}

func TestDashboardForNetworks_FollowsTheClients(t *testing.T) {
	t.Parallel()
	host := newMachineHost(t)
	defer close(host.next)
	const inside, ip = "192.168.7.20:5000", "192.168.7.1:8080"
	s := newNetworkSite(t, host.URL, keyedClient, "")
	assert.Equal(t, noPart, s.opens(inside, ip))
	s.setClients(keyedClient + houseClient)
	assert.Equal(t, everyPart, s.opens(inside, ip))

	// A stream from the network and one from this machine, which needs no client for it.
	stream := func(addr string) (ended chan struct{}) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = addr
			s.h.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/card/stream", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed below, once it has ended
		require.NoError(t, err)
		_, err = bufio.NewReader(resp.Body).ReadString('\n')
		require.NoError(t, err)
		ended = make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			close(ended)
		}()
		return ended
	}
	network, local := stream(inside), stream("127.0.0.1:5000")
	s.setClients(keyedClient)
	assert.Equal(t, noPart, s.opens(inside, ip), "closed as soon as the network is taken away")
	select {
	case <-network:
	case <-time.After(5 * time.Second):
		t.Error("a stream that was open goes on")
	}
	select {
	case <-local:
		t.Error("the change has ended somebody else's stream")
	case <-time.After(100 * time.Millisecond):
	}
}
