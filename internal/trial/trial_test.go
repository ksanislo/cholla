package trial

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	agentsKey = "agents-key-0000000000000000"
	viewerKey = "viewer-key-0000000000000000"
)

// gateway answers like a Cholla, as far as the trial looks.
type gateway struct {
	refuses func(r *http.Request) int // a status for a fault
	models  int
	places  int
	peer    bool
	loaded  string // "-" for none
	rank    string
	rename  map[string]string // a host by the name it has in the new settings
	more    string            // a second host, with the model large-chat
	url2    string            // the URL of the second host, default: http://host-2:19002
	gone    string            // a name that is not there
	clients []string          // who may use host-1, default: agents and home
	full    bool
	state   string // of host-1, default: healthy
	unknown string // what names that it does not know mean, "-" if it does not tell
}

// called is the name of a host in the settings of this gateway.
func (g gateway) called(name string) string { return cmp.Or(g.rename[name], name) }

// status is that of every endpoint. A second host is the same with another name.
func (g gateway) status() string {
	loaded := map[bool]string{false: `{"model":"small-chat"}`}[g.loaded == "-"]
	hosts := fmt.Sprintf(`{"name":%q,"url":"http://host-1:19001","status":%q,"peer":%t,"model_count":%d,"loaded_models":[%s]}`, g.called("host-1"), cmp.Or(g.state, healthy), g.peer, g.models, loaded)
	if g.more != "" {
		hosts += fmt.Sprintf(`,{"name":%q,"url":%q,"status":%q,"model_count":1,"loaded_models":[]}`, g.called("host-2"), cmp.Or(g.url2, "http://host-2:19002"), g.more)
	}
	unknown := fmt.Sprintf(`,"unknown_names":{"answered_by":%q}`, g.unknown)
	if g.unknown == "-" {
		unknown = ""
	}
	return `{"endpoints":[` + hosts + `]` + unknown + `}`
}

func (g gateway) catalogue() string {
	clients := g.clients
	if clients == nil {
		clients = []string{"agents", "home"}
	}
	list, _ := json.Marshal(clients)
	hosts, second, models := fmt.Sprintf(`{"name":%q,"clients":%s}`, g.called("host-1"), list), "", ""
	if g.more != "" {
		hosts += fmt.Sprintf(`,{"name":%q,"clients":["agents"]}`, g.called("host-2"))
		second = `,{"state":"absent"}`
		models = `,{"name":"large-chat","marks":[{"state":"absent"},{"state":"installed"}]}`
	}
	if g.gone != "spare" {
		models += `,{"name":"spare","marks":[{"state":"installed"}` + second + `]}`
	}
	return fmt.Sprintf(`{"catalogue":{"hosts":[%s],"models":[{"name":"small-chat","marks":[{"state":"loaded"}%s]}%s]}}`, hosts, second, models)
}

func (g gateway) fleet() domain.FleetReport {
	step := domain.FleetStepLoaded
	if g.full {
		step = domain.FleetStepIdleSwap
	}
	report := domain.FleetReport{Models: []domain.FleetModel{{ID: "small-chat", Kind: domain.FleetKindModel, Places: g.places, Context: 1000, Step: step}}}
	if g.more == healthy {
		report.Models = append(report.Models, domain.FleetModel{ID: "large-chat", Kind: domain.FleetKindModel, Places: 3, Context: 9000, Step: domain.FleetStepIdleSwap})
	}
	if g.gone != "old-name" {
		report.Models = append(report.Models, domain.FleetModel{ID: "old-name", Kind: domain.FleetKindQuality, Places: g.places, Context: 1000, Step: step})
	}
	return report
}

func (g gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.refuses != nil {
		if status := g.refuses(r); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	viewer := r.Header.Get(constants.HeaderXOllaViewerKey)
	if key != agentsKey && viewer != viewerKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case endpointsPath:
		fmt.Fprint(w, g.status())
	case "/internal/status/models":
		if r.URL.Query().Get("catalogue") != "true" {
			fmt.Fprint(w, `{"total_models":1}`) // it is only there when it is asked for
			return
		}
		fmt.Fprint(w, g.catalogue())
	case modelsPath:
		fmt.Fprint(w, `{"data":[{"id":"small-chat"}]}`)
	case "/internal/stats/requests":
		fmt.Fprint(w, `{"recent":[{"id":""},{"id":"another","rank":1},{"id":"its-own"}]}`)
	case domain.FleetPath:
		_ = json.NewEncoder(w).Encode(g.fleet())
	case chatPath, messagesPath:
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "small-chat" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set(constants.HeaderXOllaEndpoint, "host-1")
		w.Header().Set(constants.HeaderXOllaRequestID, "its-own")
		if g.rank != "" {
			w.Header().Set(constants.HeaderXOllaRank, g.rank)
		}
		fmt.Fprint(w, `{"content":"OK"} message_stop [DONE]`)
	}
}

func serve(t *testing.T, g gateway) string {
	t.Helper()
	s := httptest.NewServer(g)
	t.Cleanup(s.Close)
	return s.URL
}

func prepared(t *testing.T, stage, live gateway) (*Trial, *strings.Builder) {
	t.Helper()
	keys := t.TempDir()
	for name, key := range map[string]string{"agents": agentsKey, "viewer": viewerKey} {
		require.NoError(t, os.WriteFile(filepath.Join(keys, name), []byte(key+"\n"), 0o600))
	}
	cfg := &config.Config{Clients: []config.ClientConfig{
		{Name: "agents", KeyFile: filepath.Join(keys, "agents")},
		{Name: "hashed", KeyHash: "sha256:00"},
	}}
	cfg.Dashboard.ViewerKeyFile = filepath.Join(keys, "viewer")
	out := &strings.Builder{}
	trial := &Trial{Config: cfg, Out: out, Stage: serve(t, stage), Live: serve(t, live), settling: time.Millisecond, freeWait: time.Millisecond}
	trial.Prepare()
	return trial, out
}

func TestTrial_Passes(t *testing.T) {
	t.Parallel()
	same := gateway{models: 1, places: 2}
	trial, out := prepared(t, same, same)
	assert.Zero(t, trial.Run(t.Context()), out.String())
	assert.Contains(t, out.String(), "not tried: hashed", "what was not tried is said")
	assert.NotContains(t, out.String(), agentsKey)
	assert.NotContains(t, out.String(), viewerKey)
	require.NoError(t, trial.One(t.Context()))
	trial.Config.Discovery.Static.Endpoints = []config.EndpointConfig{{Name: "host-1"}}
	require.NoError(t, trial.One(t.Context()))
}

func TestTrial_AnswerOfALinkedGatewayIsNotEnough(t *testing.T) {
	t.Parallel()
	g := gateway{models: 1, peer: true}
	trial, _ := prepared(t, g, g)
	require.NoError(t, trial.One(t.Context()), "it has no hosts of its own")
	trial.Config.Discovery.Static.Endpoints = []config.EndpointConfig{{Name: "host-2"}, {Name: "host-1", Peer: true}}
	require.ErrorContains(t, trial.One(t.Context()), "none of its own hosts")
}

func TestTrial_LoadsNothing(t *testing.T) {
	t.Parallel()
	asked := false
	watch := func(r *http.Request) int {
		asked = asked || r.Method == http.MethodPost
		return 0
	}
	trial, out := prepared(t, gateway{models: 1, places: 2, loaded: "-", refuses: watch}, gateway{models: 1, places: 2, refuses: watch})
	err := trial.One(t.Context())
	require.ErrorContains(t, err, "Load a model first")
	require.ErrorIs(t, err, ErrHosts)
	require.NoError(t, trial.Loaded(t.Context()), "it has none of the hosts of this config")
	trial.Config.Discovery.Static.Endpoints = []config.EndpointConfig{{Name: "host-1"}}
	require.Error(t, trial.Loaded(t.Context()))
	trial.Config.Discovery.Static.Endpoints = nil
	assert.NotZero(t, trial.Run(t.Context()), out.String())
	assert.False(t, asked, "it does not guess either, though models are listed")
	trial.Local.Accept = []string{"Load a model first"}
	assert.NotZero(t, trial.Run(t.Context()), "nobody can do without an answer")

	// The live one has the model loaded, but no place: it might load it at another host.
	full := gateway{models: 1, places: 2, full: true, refuses: watch}
	trial, out = prepared(t, gateway{models: 1, places: 2}, full)
	assert.NotZero(t, trial.Run(t.Context()))
	assert.False(t, asked, out.String())
	assert.Contains(t, out.String(), "the rank of agents: cannot be compared")
}

// A name that nothing knows may mean a model that is not loaded, which a request would then load.
func TestTrial_AnUnknownNameLoadsNothing(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		model   string
		aliases map[string][]string
		want    string
	}{
		"a loaded model":                 {model: "small-chat"},
		"another model":                  {model: "large-chat", want: "stands for large-chat"},
		"an alias of another model":      {model: "best", aliases: map[string][]string{"Best": {"large-chat"}}, want: "stands for Best"},
		"an alias of a loaded one":       {model: "best", aliases: map[string][]string{"best": {"small-chat"}}},
		"an alias that is the default":   {aliases: map[string][]string{"default": {"large-chat"}}, want: "stands for default"},
		"there is none, as with a model": {},
	} {
		asked := false
		watch := func(r *http.Request) int {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				asked = asked || bytes.Contains(body, []byte("a-name-that-nothing-knows"))
			}
			return 0
		}
		g := gateway{models: 1, places: 2, refuses: watch}
		trial, out := prepared(t, g, g)
		trial.Config.DefaultModel, trial.Config.ModelAliases = tt.model, tt.aliases
		trial.Run(t.Context())
		assert.Equal(t, tt.want == "", asked, "%s: %s", name, out)
		assert.Contains(t, out.String(), tt.want, name)
	}
}

// What such a name means at the live one is for that one to say. The settings that are tried may
// have another default model, or none.
func TestTrial_TheLiveOneIsNotMadeToLoad(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		live gateway
		want string // why it was not asked
	}{
		"it has no default":                {live: gateway{}},
		"its default is loaded":            {live: gateway{unknown: "small-chat"}},
		"its default is not loaded":        {gateway{unknown: "large-chat", more: healthy}, "it means large-chat there"},
		"its default is not in its report": {gateway{unknown: "elsewhere"}, "it means elsewhere there"},
		"it does not tell":                 {gateway{unknown: "-"}, "it does not tell"},
		"a task might have to be loaded":   {gateway{full: true}, "one of its tasks may answer it"},
	} {
		for _, here := range []string{"", "small-chat"} {
			asked := 0
			tt.live.models, tt.live.places = 1, 2
			tt.live.refuses = func(r *http.Request) int {
				if r.URL.Path == chatPath {
					body, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(body))
					if bytes.Contains(body, []byte("a-name-that-nothing-knows")) {
						asked++
					}
				}
				return 0
			}
			trial, out := prepared(t, gateway{models: 1, places: 2}, tt.live)
			trial.Config.DefaultModel = here
			require.NoError(t, trial.findLoaded(t.Context()))
			trial.names(t.Context())
			trial.sum()
			if tt.want == "" {
				assert.Equal(t, 1, asked, "%s: %s", name, out)
				continue
			}
			assert.Zero(t, asked, "%s: %s", name, out)
			assert.Contains(t, out.String(), "an unknown name: the live one was not asked, "+tt.want, name)
			assert.Contains(t, out.String(), "ok    an unknown name", "the new one is tried all the same")
		}
	}
}

func TestTrial_OneTellsWhoseFaultItIs(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		header string
		status int
		hosts  bool
		slow   bool
	}{
		"not now":            {"Retry-After", http.StatusServiceUnavailable, true, false},
		"without a time":     {"", http.StatusServiceUnavailable, false, false},
		"by the host":        {constants.HeaderXOllaEndpoint, http.StatusInternalServerError, true, false},
		"by the gateway":     {"", http.StatusInternalServerError, false, false},
		"it knows no key":    {"", http.StatusUnauthorized, false, false},
		"too many at a time": {"", http.StatusTooManyRequests, true, false},
		"no host in reach":   {"", http.StatusBadGateway, false, false},
		"the host is slow":   {"", http.StatusBadGateway, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			trial, _ := prepared(t, gateway{}, gateway{})
			good := gateway{models: 1, places: 1}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != chatPath {
					good.ServeHTTP(w, r)
					return
				}
				if tt.header != "" {
					w.Header().Set(tt.header, "1")
				}
				if tt.slow {
					time.Sleep(60 * time.Millisecond)
				}
				w.WriteHeader(tt.status)
			}))
			defer s.Close()
			trial.Stage = s.URL
			trial.Config.Proxy.ResponseHeaderTimeout = time.Hour
			if tt.slow {
				trial.Config.Proxy.ResponseHeaderTimeout = 50 * time.Millisecond
			}
			err := trial.One(t.Context())
			require.Error(t, err)
			assert.Equal(t, tt.hosts, errors.Is(err, ErrHosts), err)
		})
	}
}

// What differs at one host must not hide what is wrong at another.
func TestTrial_Compare(t *testing.T) {
	t.Parallel()
	one, two := gateway{models: 1, places: 2}, gateway{models: 1, places: 2, more: healthy}
	with := func(g gateway, change func(*gateway)) gateway { change(&g); return g }
	for name, tt := range map[string]struct {
		stage, live gateway
		wrong       []string
		left        string
	}{
		"the same": {two, two, nil, ""},
		"a host is gone": {with(one, func(g *gateway) { g.gone = "old-name" }), two,
			[]string{"no model large-chat", "the host host-2 is gone", "the name old-name is gone"}, "the host host-2: it is gone"},
		"a host is new, another one has less": {with(two, func(g *gateway) { g.gone = "spare" }), one,
			[]string{"host-1 has no model spare"}, "the host host-2: it is new"},
		"a host is new, and fewer places": {with(two, func(g *gateway) { g.places = 1 }), one,
			[]string{"small-chat has 1 places with a context of 1000, live 2 with 1000"}, "places and context of old-name: host-2 may have it"},
		"down on both sides": {with(two, func(g *gateway) { g.more = "offline"; g.clients = []string{"agents"} }), with(two, func(g *gateway) { g.more = "offline" }),
			[]string{"the client home is gone"}, "the host host-2: it is offline for the live one"},
		"down here only": {with(two, func(g *gateway) { g.more = "offline" }), two, []string{"host-2 is offline", "no model large-chat"}, ""},
		"a client may use less": {with(two, func(g *gateway) { g.clients = []string{"home"} }), two,
			[]string{"the client agents may not use host-1 any more"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			trial, _ := prepared(t, tt.stage, tt.live)
			c := trial.compare(t.Context())
			assert.Equal(t, tt.wrong, c.wrong)
			assert.Contains(t, strings.Join(c.left, "\n"), tt.left)
		})
	}
	// A client with a new key that the live one does not know, and then nobody it knows.
	trial, _ := prepared(t, with(two, func(g *gateway) { g.gone = "old-name" }), two)
	trial.Config.Clients = append([]config.ClientConfig{{Name: "changed"}}, trial.Config.Clients...)
	trial.keys["changed"] = "another-key-00000000000000"
	assert.Contains(t, trial.compare(t.Context()).wrong, "the name old-name is gone")
	delete(trial.keys, "agents")
	assert.Contains(t, strings.Join(trial.compare(t.Context()).wrong, "\n"), "names, places and contexts: cannot be compared")

	trial, out := prepared(t, with(one, func(g *gateway) { g.gone = "old-name" }), two)
	trial.Local.Accept = []string{"host-2 is gone", "no model large-chat"}
	assert.Equal(t, 1, trial.Run(t.Context()), out.String())
	assert.Contains(t, out.String(), "BAD   the name old-name is gone", "accepting one thing hides no other")
	assert.Contains(t, out.String(), "sum   NOT compared or tried: the host host-2: it is gone")
}

// A host that is only renamed is no host that is gone, and what it offers is still compared, under
// the name it has now.
func TestTrial_ARenamedHost(t *testing.T) {
	t.Parallel()
	two := gateway{models: 1, places: 2, more: healthy}
	renamed := func(change func(*gateway)) gateway {
		g := two
		g.rename = map[string]string{"host-2": "host-9"}
		change(&g)
		return g
	}
	const note = "the host host-2 is now called host-9"
	// Without the new name the models of host-2 would be looked for at a host that is not there.
	trial, _ := prepared(t, renamed(func(*gateway) {}), two)
	c := trial.compare(t.Context())
	assert.Empty(t, c.wrong)
	assert.Empty(t, c.left)
	assert.Equal(t, []string{note}, c.notes)

	// The new name hides nothing: what is wrong at it is still found.
	trial, _ = prepared(t, renamed(func(g *gateway) { g.more = "offline" }), two)
	c = trial.compare(t.Context())
	assert.Equal(t, []string{"host-9 is offline", "no model large-chat"}, c.wrong)
	assert.Equal(t, []string{note}, c.notes)

	// What is said, and not only collected.
	trial, out := prepared(t, renamed(func(*gateway) {}), two)
	assert.Zero(t, trial.Run(t.Context()), out.String())
	assert.Contains(t, out.String(), "note  "+note, out.String())
	assert.NotContains(t, out.String(), "is gone", out.String())
}

// Two hosts whose URLs differ only by a query string share one display URL, so the rename match
// must not take the host that is there for the new name of the one that is gone.
func TestTrial_ARenameDoesNotHideAGoneHost(t *testing.T) {
	t.Parallel()
	live := gateway{models: 1, places: 2, more: healthy, url2: "http://host-1:19001"}
	trial, _ := prepared(t, gateway{models: 1, places: 2}, live)
	c := trial.compare(t.Context())
	assert.Contains(t, c.wrong, "the host host-2 is gone")
	assert.Empty(t, c.notes, "host-1 is no new name for host-2")
}

func TestTrial_Ranks(t *testing.T) {
	t.Parallel()
	trial, out := prepared(t, gateway{models: 1, rank: "5"}, gateway{models: 1, rank: "9"})
	trial.Config.Proxy.Queue.Enabled = true
	trial.Local.Accept = []string{"the rank of somebody"}
	require.NoError(t, trial.findLoaded(t.Context()))
	trial.ranks(t.Context())
	assert.Equal(t, 1, trial.faults)
	assert.Contains(t, out.String(), "the rank of agents: a 9 counts as 5, live as 9")
	trial.Local.Accept = []string{"the rank of agents: a 9 counts as 5"}
	trial.ranks(t.Context())
	assert.Equal(t, 1, trial.faults, "a difference that is wanted")

	// One that was just installed has no host that answers, so no rank can be lost.
	down := func(r *http.Request) int {
		return map[string]int{domain.FleetPath: http.StatusServiceUnavailable}[r.URL.Path]
	}
	trial, out = prepared(t, gateway{models: 1, rank: "5"}, gateway{refuses: down, state: "offline"})
	trial.Config.Proxy.Queue.Enabled = true
	require.NoError(t, trial.findLoaded(t.Context()))
	trial.ranks(t.Context())
	assert.Zero(t, trial.faults, out.String())
	assert.Contains(t, strings.Join(trial.left, "\n"), "the rank of agents: the live one has no host that works")
	trial, _ = prepared(t, gateway{models: 1, rank: "5"}, gateway{refuses: down})
	trial.Config.Proxy.Queue.Enabled = true
	require.NoError(t, trial.findLoaded(t.Context()))
	trial.ranks(t.Context())
	assert.Equal(t, 1, trial.faults, "but one whose hosts are only busy has a rank to lose")
}

func TestTrial_Finds(t *testing.T) {
	t.Parallel()
	good := gateway{models: 1, places: 2}
	refuse := func(status int, when func(*http.Request) bool) func(*http.Request) int {
		return func(r *http.Request) int {
			if when(r) {
				return status
			}
			return 0
		}
	}
	for name, tt := range map[string]struct {
		stage gateway
		want  string
	}{
		"fewer models": {gateway{models: 0, places: 2}, "host-1 has 0 models, live 1"},
		"fewer places": {gateway{models: 1, places: 1}, "1 places"},
		"open to all": {gateway{models: 1, places: 2, refuses: refuse(http.StatusNoContent, func(r *http.Request) bool {
			return r.Header.Get("Authorization") == "" && r.URL.Path == modelsPath
		})}, "no key: 204, live 401"},
		"a key is not accepted": {gateway{models: 1, places: 2, refuses: refuse(http.StatusUnauthorized, func(r *http.Request) bool {
			return r.Header.Get("Authorization") == "Bearer "+agentsKey && r.URL.Path == modelsPath
		})}, "agents gets 401"},
		"no Anthropic": {gateway{models: 1, places: 2, refuses: refuse(http.StatusBadGateway, func(r *http.Request) bool {
			return r.URL.Path == messagesPath
		})}, "the Anthropic API: answered with 502"},
		"the dashboard is open": {gateway{models: 1, places: 2, refuses: refuse(http.StatusOK, func(r *http.Request) bool {
			return r.URL.Path == "/internal/stats/history"
		})}, "/internal/stats/history without a right: 200, live 401"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			trial, out := prepared(t, tt.stage, good)
			assert.NotZero(t, trial.Run(t.Context()))
			assert.Contains(t, out.String(), tt.want)
		})
	}
}

// pages are the ones that need no key, and that the access policy answers by the address the
// request comes from.
var pages = []string{"/", "/internal/ui/", endpointsPath, "/internal/stats/requests", "/internal/stats/history", placesPath}

// pagesAs serves the pages as a Cholla does: one of the machine may read them, one that says it
// came through a proxy may not. reads is false for a gateway that does not read that header, and
// open names a page that it leaves to everybody.
func pagesAs(t *testing.T, g gateway, local, reads bool, open string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		known := r.Header.Get("Authorization") != "" || r.Header.Get(constants.HeaderXOllaViewerKey) != ""
		if !known && slices.Contains(pages, r.URL.Path) {
			if r.URL.Path == open {
				w.WriteHeader(http.StatusOK)
				return
			}
			switch {
			case reads && r.Header.Get("Forwarded") != "":
				w.WriteHeader(http.StatusForbidden)
			case !local:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		g.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// The staged one is asked on the machine, where every caller counts as one of it, and the live one
// over the network, where none does. So both are asked as from outside, or the comparison says
// nothing. Where the staged one lets a stranger in, the live one is asked the same way: its refusal
// is a fault, and both letting one in is said and left out.
func TestTrial_PagesAreAskedAlike(t *testing.T) {
	t.Parallel()
	same := gateway{models: 1, places: 2}
	trial, out := prepared(t, same, same)
	trial.Stage, trial.Live = pagesAs(t, same, true, true, ""), pagesAs(t, same, false, true, "")
	trial.pages(t.Context())
	assert.Zero(t, trial.faults, out.String())
	assert.Contains(t, out.String(), "ok    /internal/stats/history without a right: 403 as live", out.String())
	assert.NotContains(t, out.String(), "without a right: 200", out.String())

	// One that does not read the header lets a stranger in while the live one refuses: a fault,
	// though it may be only an old version. The false alarm is taken on purpose.
	trial, out = prepared(t, same, same)
	trial.Stage, trial.Live = pagesAs(t, same, true, false, ""), pagesAs(t, same, false, true, "")
	trial.pages(t.Context())
	trial.sum()
	assert.NotZero(t, trial.faults, out.String())
	assert.Contains(t, out.String(), "BAD   /internal/stats/history without a right: 200, live 403", out.String())

	// The dashboard is open on the staged one while the live one refuses a stranger: a fault, so
	// that a release that opens the dashboard does not pass the gate.
	trial, out = prepared(t, same, same)
	trial.Stage, trial.Live = pagesAs(t, same, true, true, "/internal/stats/history"), pagesAs(t, same, false, true, "")
	trial.pages(t.Context())
	trial.sum()
	assert.NotZero(t, trial.faults, out.String())
	assert.Contains(t, out.String(), "BAD   /internal/stats/history without a right: 200, live 403", out.String())

	// Both let a stranger in: there is no answer to compare, and it is no fault of the new one
	// alone, so that is said and nothing is passed as ok.
	trial, out = prepared(t, same, same)
	trial.Stage, trial.Live = pagesAs(t, same, false, true, "/internal/stats/history"), pagesAs(t, same, false, true, "/internal/stats/history")
	trial.pages(t.Context())
	trial.sum()
	assert.Zero(t, trial.faults, out.String())
	assert.Contains(t, out.String(), "/internal/stats/history without a right: NOT compared, a request from outside is let in by both", out.String())
	assert.NotContains(t, out.String(), "ok    /internal/stats/history without a right", out.String())
}

func TestTrial_ExtraRequests(t *testing.T) {
	t.Parallel()
	same := gateway{models: 1, places: 2}
	trial, out := prepared(t, same, same)
	trial.Local.Requests = []Extra{
		{Client: "agents", Model: "small-chat", Endpoint: "host-1"},
		{Client: "agents", Model: "small-chat", Endpoint: "host-2"},
		{Client: "agents", Model: "unknown", Status: http.StatusNotFound},
		{Client: "hashed", Model: "small-chat"},
	}
	trial.extras(t.Context())
	assert.Equal(t, 2, trial.faults, out.String())
	assert.Contains(t, out.String(), `wanted 200 from "host-2"`)
	assert.Contains(t, out.String(), "no key of client hashed")
}

func TestTrial_Peers(t *testing.T) {
	t.Parallel()
	report := domain.FleetReport{}
	status := http.StatusOK
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer peer-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(report)
	}))
	defer peer.Close()
	trial, _ := prepared(t, gateway{}, gateway{})
	trial.Config.Discovery.Static.Endpoints = []config.EndpointConfig{
		{Name: "host-1", URL: "http://127.0.0.1:9"}, // no gateway, so not asked
		{Name: "other-site", URL: peer.URL + "/", Peer: true, Auth: &config.AuthConfig{Type: "bearer", Token: "peer-token"}},
	}
	require.NoError(t, trial.Peers(t.Context()))
	report.Changing = true
	require.ErrorContains(t, trial.Peers(t.Context()), "being changed itself")
	report.Changing, status = false, http.StatusServiceUnavailable
	require.ErrorContains(t, trial.Peers(t.Context()), "not well")
	peer.Close()
	require.ErrorContains(t, trial.Peers(t.Context()), "not well")
}

func TestTrial_NewWarnings(t *testing.T) {
	t.Parallel()
	const live = `{"timestamp":"2027-01-01 07:38:37","level":"WARN","msg":"Endpoint slow","ms":1200}
2027/01/01 07:00:00 WARN  no viewer key for 10 minutes`
	for name, tt := range map[string]struct {
		stage string
		want  int
	}{
		"the same with other numbers": {`{"timestamp":"2027-01-02 09:00:00","level":"INFO","msg":"ok"}
2027/01/02 08:00:01 WARN  no viewer key for 2 minutes`, 0},
		"a new error, twice":     {"2027/01/02 08:00:01 ERROR lost\n2027/01/02 08:00:02 ERROR lost", 1},
		"with colours":           {"08:00 \x1b[33mWARN\x1b[0m something else", 1},
		"accepted":               {"08:00 WARN all right, really", 0},
		"by the trial's own key": {"08:00 WARN Client rejected", 0},
		"by its own stranger":    {`{"level":"WARN","msg":"dashboard access denied","reason":"came through a proxy without the viewer key"}`, 0},
		"another message":        {`{"timestamp":"2027-01-01 07:38:37","level":"WARN","msg":"Endpoint gone","ms":1200}`, 1},
		"now an error":           {`{"timestamp":"2027-01-01 07:38:37","level":"ERROR","msg":"Endpoint slow","ms":1200}`, 1},
		"the same, more to it":   {`{"timestamp":"2027-01-01 07:38:37","level":"WARN","msg":"Endpoint slow","ms":5,"host":"a"}`, 0},
		"a slow host at a start": {`{"level":"WARN","msg":"Starting without all endpoints, the others are still being asked","waiting_for":["a"]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			trial := &Trial{Out: &strings.Builder{}, Local: Local{Accept: []string{"all right", ""}}}
			assert.Equal(t, tt.want, trial.NewWarnings(strings.NewReader(tt.stage), strings.NewReader(live)))
		})
	}
}

func TestReadLocal(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "trial.yaml")
	local, err := ReadLocal(file)
	require.NoError(t, err)
	assert.Empty(t, local.Requests)
	require.NoError(t, os.WriteFile(file, []byte("requests: [{model: a, status: 404}]"), 0o600))
	local, err = ReadLocal(file)
	require.NoError(t, err)
	assert.Equal(t, []Extra{{Model: "a", Status: 404}}, local.Requests)
	require.NoError(t, os.WriteFile(file, []byte("request: []"), 0o600))
	_, err = ReadLocal(file)
	require.Error(t, err, "a check that is not made must not look like one that passed")
}
