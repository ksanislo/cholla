package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// fleetOfHosts is an Olla with a loaded Saguaro, a held one, one that only other clients may
// use, and a peer that has shown a host of its own.
type fleetOfHosts struct {
	*Application
	ready, held *domain.Endpoint
	running     int64
}

func newFleetOfHosts() *fleetOfHosts {
	f := &fleetOfHosts{}
	saguaro := func(name string, holds ...domain.Hold) *domain.Endpoint {
		return &domain.Endpoint{
			Name: name, URLString: "http://" + name + ".internal:8080/?key=url-secret", Type: "saguaro", Status: domain.StatusHealthy, MaxActive: 4,
			LoadedModelsFormat: domain.LoadedModelsSaguaro, AuthHeaderName: "Authorization", AuthHeaderValue: "Bearer auth-secret",
			Headers:      map[string]string{"X-Extra": "header-secret"},
			Availability: domain.NewAvailability(func() []domain.Hold { return holds }, false, 0),
		}
	}
	f.ready, f.held = saguaro("ready"), saguaro("held", domain.Hold{Path: "/run/hold-secret", Note: "note-secret"})
	f.ready.Availability.SetVersion("1.4.5")
	f.ready.Availability.SetInstalled([]domain.InstalledModel{{Name: "Big", Loaded: true, Aliases: []string{"nick"}}, {Name: "Small", Context: 4096, Slots: 2}})
	f.ready.Availability.SetKeptAway([]*domain.ModelInfo{{Name: "filter-secret"}})
	f.setBackend(8<<30, nil)
	other, peer := saguaro("other"), saguaro("peer")
	peer.Peer = true
	peer.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r", Hosts: []domain.FleetHost{{Name: "behind-peer", Revision: "r"}}})
	endpoints := []*domain.Endpoint{peer, f.held, other, f.ready}

	f.Application = &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{},
		discoveryService: &mockDiscoveryServiceWithHealthy{endpoints: []*domain.Endpoint{f.ready}},
		repository:       &mockStatusEndpointRepository{endpoints: endpoints},
		modelRegistry:    &extrasRegistry{},
		modelsOnFn: func(e *domain.Endpoint) []balancer.ModelStatus {
			if e != f.ready {
				return []balancer.ModelStatus{}
			}
			return []balancer.ModelStatus{{Model: "Big", InUse: true, LastNeeded: new(time.Now())}, {Model: "filter-secret"}}
		},
		admissionStatsFn: func(context.Context, *domain.Client) (domain.AdmissionStats, bool) {
			return domain.AdmissionStats{
				Clients:   []domain.ClientLoad{{Name: "client-secret"}},
				Endpoints: []domain.EndpointLoad{{Name: "ready", Running: f.running, Others: 1, MaxActive: 4}, {Name: "other", Running: 3}},
			}, true
		},
	}
	f.liveNaming.Store(&modelNaming{})
	f.SetFleetFn(func(context.Context, []*domain.Endpoint, []balancer.FleetOffer) domain.FleetReport {
		return domain.FleetReport{Version: domain.FleetReportVersion, Available: true}
	})
	return f
}

func (f *fleetOfHosts) setBackend(used int64, share *float64) {
	state := domain.BackendState{
		At: time.Now(), Loaded: []string{"big"}, Hardware: &domain.Hardware{RAMTotal: 64 << 30, Cards: []domain.Card{{Name: "card", Total: 16 << 30, Used: used}}},
		Error: &domain.LoadError{Code: "no_room", Message: "it did not fit", At: time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)},
	}
	if share != nil {
		state.Load = &domain.LoadProgress{Share: share}
	}
	f.ready.Availability.SetBackend(state)
}

func gateway(show bool) *domain.Client {
	view := domain.HostView{Access: domain.HostsNone}
	if show {
		view = domain.HostView{Access: domain.HostsFull, Named: true}
	}
	return &domain.Client{Name: "gateway", Hosts: view, Keychain: map[string]domain.ClientCredential{"ready": {}, "held": {}, "peer": {}}}
}

func (f *fleetOfHosts) ask(ctx context.Context, client *domain.Client, query string) (report domain.FleetReport, body string, took time.Duration) {
	if client != nil {
		ctx = domain.WithClient(ctx, client)
	}
	rec, start := httptest.NewRecorder(), time.Now()
	f.fleetHandler(rec, httptest.NewRequest(http.MethodGet, domain.FleetPath+query, http.NoBody).WithContext(ctx))
	_ = json.Unmarshal(rec.Body.Bytes(), &report)
	return report, rec.Body.String(), time.Since(start)
}

func TestFleetHosts(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	plain, _, _ := f.ask(t.Context(), gateway(true), "")
	for name, tt := range map[string]struct {
		client *domain.Client
		query  string
	}{
		"not asked":         {gateway(true), ""},
		"not allowed":       {gateway(false), "?hosts="},
		"no client keys":    {nil, "?hosts="},
		"not even that one": {gateway(false), "?hosts=x&details=y"},
	} {
		report, body, _ := f.ask(t.Context(), tt.client, tt.query)
		assert.Empty(t, report.HostsRevision, name)
		assert.NotContains(t, body, "hosts", name)
		assert.Equal(t, plain.Revision, report.Revision, name)
	}

	report, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	assert.Equal(t, plain.Revision, report.Revision, "routing sees no change")
	require.Len(t, report.Hosts, 2, "neither the peer, nor its hosts, nor what the client may not use")
	assert.NotContains(t, body, "secret")
	assert.NotContains(t, body, ".internal")
	assert.NotContains(t, body, "last_needed")

	held, ready := report.Hosts[0], report.Hosts[1]
	assert.Equal(t, []string{"held", "held", "healthy"}, []string{held.Name, held.Paused, held.Status})
	assert.Equal(t, &domain.EndpointLoad{Name: "ready", Running: 0, Others: 1, MaxActive: 4}, ready.Places)
	require.Len(t, ready.LoadedModels, 1)
	assert.True(t, ready.LoadedModels[0].InUse)
	require.NotNil(t, ready.Details)
	assert.Equal(t, "1.4.5", ready.Details.Host.Version)
	assert.Equal(t, "Saguaro", ready.Details.Host.Program)
	assert.Equal(t, "it did not fit", ready.Details.Host.Error.Message)
	assert.Equal(t, int64(8<<30), ready.Details.Host.Hardware.Cards[0].Used)
	require.Len(t, ready.Details.Models, 2)
	assert.Equal(t, "Big", ready.Details.Models[0].Model)
	assert.Equal(t, []string{"nick"}, ready.Details.Models[0].Aliases)
	assert.False(t, ready.Details.Models[0].NotLoaded)
	assert.Equal(t, "Small", ready.Details.Models[1].Model)
	assert.True(t, ready.Details.Models[1].NotLoaded)
	assert.Equal(t, int64(4096), ready.Details.Models[1].Context)

	// Only what is new is sent again.
	have := "?hosts=" + string(report.HostsRevision) + "&details=" + held.Revision + "." + ready.Revision
	again, _, _ := f.ask(t.Context(), gateway(true), have)
	assert.Nil(t, again.Hosts)
	assert.Equal(t, report.HostsRevision, again.HostsRevision)
	f.running = 2
	moved, _, _ := f.ask(t.Context(), gateway(true), have)
	require.Len(t, moved.Hosts, 2)
	assert.Equal(t, int64(2), moved.Hosts[1].Places.Running)
	assert.Nil(t, moved.Hosts[1].Details, "the caller has them")
	f.setBackend(8<<30+1<<20, nil)
	same, _, _ := f.ask(t.Context(), gateway(true), "?hosts="+string(moved.HostsRevision)+"&details="+held.Revision+"."+ready.Revision)
	assert.Nil(t, same.Hosts, "nobody would notice a megabyte")
	f.setBackend(12<<30, nil)
	grown, _, _ := f.ask(t.Context(), gateway(true), have)
	require.Len(t, grown.Hosts, 2)
	assert.Nil(t, grown.Hosts[0].Details)
	assert.NotNil(t, grown.Hosts[1].Details)

	nothing, body, _ := f.ask(t.Context(), &domain.Client{Name: "gateway", Hosts: domain.HostView{Access: domain.HostsFull, Named: true}}, "?hosts=")
	assert.NotEmpty(t, nothing.HostsRevision)
	assert.Contains(t, body, `"hosts":[]`)
}

// The host's numbers travel with the report, and move the revision that tells the caller what
// it has, so a peer sees them move. A caller that routes by host gets none of them: they are
// for display, and its revision must stand still between changes that matter to routing.
func TestFleetHosts_Recent(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	log := stats.NewRequestLog()
	f.SetRequestLog(log)
	turn := func() {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "t", Model: "Big"}, domain.StickyAffinity{})
		progress.Attempt(f.ready, "Big")
		progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Prompt: domain.Known[int64](1000), Output: domain.Known[int64](100)})
		log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})
	}

	report, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	require.Len(t, report.Hosts, 2)
	assert.Nil(t, report.Hosts[0].Recent, "nothing ran on the held one")
	assert.Nil(t, report.Hosts[1].Recent, "nothing is known before any request")
	assert.NotContains(t, body, "recent")

	turn()
	report, _, _ = f.ask(t.Context(), gateway(true), "?hosts=")
	require.NotNil(t, report.Hosts[1].Recent, "the numbers of the host that answered")
	assert.Equal(t, 1, report.Hosts[1].Recent.Turns)
	assert.Nil(t, report.Hosts[0].Recent)

	have := "?hosts=" + string(report.HostsRevision)
	turn()
	again, _, _ := f.ask(t.Context(), gateway(true), have)
	require.Len(t, again.Hosts, 2, "the numbers moved the revision")
	assert.Equal(t, 2, again.Hosts[1].Recent.Turns)

	routed, body, _ := f.ask(t.Context(), gateway(true), "?hosts=&states=")
	require.Len(t, routed.Hosts, 2)
	for _, host := range routed.Hosts {
		assert.Nil(t, host.Recent)
	}
	assert.NotContains(t, body, "recent")
}

// What model_filter keeps away has no name in the report, whichever way the host tells of it.
func TestFleetHosts_HidesFilteredModels(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		filter  *domain.FilterConfig
		kept    []*domain.ModelInfo
		running []string
	}{
		"by another name":          {nil, []*domain.ModelInfo{{Name: "hush-70b"}}, []string{"Big", "nick", "hush-70b", "HushAlias"}},
		"not listed by the host":   {&domain.FilterConfig{Include: []string{"Big", "nick", "Small"}}, nil, []string{"Big", "nick", "hush-9b"}},
		"excluded, not listed yet": {&domain.FilterConfig{Exclude: []string{"hush-70b"}}, nil, []string{"Big", "nick", "hushalias"}},
	} {
		f := newFleetOfHosts()
		said := f.ready.Availability
		said.SetInstalled([]domain.InstalledModel{{Name: "Big", Loaded: true, Aliases: []string{"nick"}}, {Name: "Small"}, {Name: "hush-70b", Loaded: true, Aliases: []string{"hushalias"}}})
		if tt.kept != nil {
			said.KeepInstalled(func(model string) bool { return model != "hush-70b" })
		}
		said.SetKeptAway(tt.kept)
		said.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"big"}, Paused: "loading", Coming: "hushalias"})
		f.ready.ModelFilter = tt.filter
		f.modelsOnFn = func(e *domain.Endpoint) (models []balancer.ModelStatus) {
			for _, model := range tt.running {
				if e != f.ready {
					break
				}
				models = append(models, balancer.ModelStatus{Model: model})
			}
			return models
		}
		report, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
		assert.NotContains(t, strings.ToLower(body), "hush", name)
		require.Len(t, report.Hosts, 2, name)
		ready := report.Hosts[1]
		assert.Len(t, ready.LoadedModels, 2, name)
		require.Len(t, ready.Details.Models, 2, name)
		assert.Equal(t, []string{"nick"}, ready.Details.Models[0].Aliases, name)

		tt.running = tt.running[2:]
		report, _, _ = f.ask(t.Context(), gateway(true), "?hosts=")
		assert.NotNil(t, report.Hosts[1].LoadedModels, "none that may be named, which is not the same as not telling")
		assert.Empty(t, report.Hosts[1].LoadedModels, name)
	}
}

// Many hosts with much to say come one after the other, so that the report stays readable.
func TestFleetHosts_LargeReport(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	var endpoints []*domain.Endpoint
	client := &domain.Client{Name: "gateway", Hosts: domain.HostView{Access: domain.HostsFull, Named: true}, Keychain: map[string]domain.ClientCredential{}}
	for i := range domain.MaxFleetHosts + 6 {
		host := &domain.Endpoint{Name: "h" + strconv.Itoa(100+i), URLString: "http://h" + strconv.Itoa(i), Availability: domain.NewAvailability(nil, false, 0)}
		var models []domain.InstalledModel
		for j := range domain.MaxFleetHostModels + 50 {
			models = append(models, domain.InstalledModel{Name: strings.Repeat("m", 90) + strconv.Itoa(j)})
		}
		host.Availability.SetInstalled(models)
		endpoints = append(endpoints, host)
		client.Keychain[host.Name] = domain.ClientCredential{}
	}
	f.repository = &mockStatusEndpointRepository{endpoints: endpoints}
	var details []string
	for range domain.MaxFleetHosts {
		report, body, _ := f.ask(t.Context(), client, "?hosts=x&details="+strings.Join(details, "."))
		require.Less(t, len(body), 256<<10)
		require.Len(t, report.Hosts, domain.MaxFleetHosts)
		before := len(details)
		for _, host := range report.Hosts {
			if host.Details != nil {
				assert.Len(t, host.Details.Models, domain.MaxFleetHostModels)
				details = append(details, host.Revision)
			}
		}
		require.Greater(t, len(details), before)
		if len(details) == domain.MaxFleetHosts {
			break
		}
	}
	assert.Len(t, details, domain.MaxFleetHosts)
}

func TestFleetHosts_EndTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleetOfHosts()
		f.ready.Availability.SetBackend(domain.BackendState{}) // that of a host that says little, as nobody polls here
		first, _, _ := f.ask(t.Context(), gateway(true), "?hosts=")
		have := "?wait=20s&after=" + first.Revision + "&hosts=" + string(first.HostsRevision) + "&details=" + first.Hosts[0].Revision + "." + first.Hosts[1].Revision
		quiet, _, took := f.ask(t.Context(), gateway(true), have)
		assert.Equal(t, 20*time.Second, took)
		assert.Nil(t, quiet.Hosts)

		f.setBackend(8<<30, new(0.1))
		news, _, took := f.ask(t.Context(), gateway(true), have)
		assert.Equal(t, hostsPace, took, "a load does not make a report of every look")
		assert.Equal(t, first.Revision, news.Revision)
		assert.InDelta(t, 0.1, *news.Hosts[1].Details.Host.Load.Share, 0)
		f.setBackend(12<<30, nil)
		_, _, took = f.ask(t.Context(), gateway(false), have)
		assert.Equal(t, 20*time.Second, took, "no news for those who may not see it")
	})
}

// An open question goes by what the client may do when it is answered, not when it was asked.
func TestFleetHosts_ClientChanges(t *testing.T) {
	f := newFleetOfHosts()
	var ranks []int
	f.SetFleetFn(func(ctx context.Context, _ []*domain.Endpoint, _ []balancer.FleetOffer) domain.FleetReport {
		if rank, ok := constants.GetRequestRank(ctx); ok {
			ranks = append(ranks, rank.Rank)
		}
		return domain.FleetReport{Version: domain.FleetReportVersion, Available: true}
	})
	f.Config.Discovery.Static.Endpoints = []config.EndpointConfig{{Name: "ready", ReservedSlots: 1}}
	f.SetMembers(&Members{Config: f.Config})
	asked := gateway(true)
	domain.NewClientAccount(asked)
	report, _, _ := f.ask(t.Context(), asked, "?hosts=")
	assert.NotEmpty(t, report.Hosts)
	assert.Empty(t, ranks)

	now, low := gateway(false), 2
	now.MaxRank = &low
	asked.Account().Update(now)
	report, _, _ = f.ask(t.Context(), asked, "?hosts=")
	assert.Empty(t, report.Hosts)
	assert.Equal(t, []int{2}, ranks)
}

// What a caller that routes by host gets, and that nobody else gets any of it.
func TestFleetHosts_Routed(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	taken, free := int64(16_000), 2
	f.SetSharesFn(func(_ context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
		shares := map[string]*domain.FleetShare{}
		for _, e := range endpoints {
			shares[e.Name] = &domain.FleetShare{Free: free, Places: 3, Overtake: []int{0, 1}, ContextTotal: 160_000, ContextActive: taken}
		}
		return shares
	})
	old, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	for _, word := range []string{"for_you", "abilities", "host_names", `"state"`} {
		assert.NotContains(t, body, word)
	}
	for _, client := range []*domain.Client{nil, gateway(false)} {
		report, body, _ := f.ask(t.Context(), client, "?hosts=&states=")
		assert.Equal(t, old.Revision, report.Revision)
		for _, word := range []string{"for_you", "abilities", "host_names", "hosts"} {
			assert.NotContains(t, body, word)
		}
	}

	first, body, _ := f.ask(t.Context(), gateway(true), "?hosts=&states=")
	assert.NotContains(t, body, "secret")
	assert.Equal(t, []string{domain.FleetAbilityHost}, first.Abilities)
	assert.Equal(t, []string{"held", "ready"}, first.HostNames)
	require.Len(t, first.Hosts, 2)
	assert.Equal(t, &domain.FleetShare{Free: 2, Places: 3, Overtake: []int{0, 1}, ContextTotal: 160_000, ContextActive: 16_000}, first.Hosts[1].ForYou)
	assert.Equal(t, &domain.FleetShare{Free: 0, Places: 3, ContextTotal: 160_000, ContextActive: 16_000}, first.Hosts[0].ForYou, "it is on hold")

	have := "?hosts=x&states=" + first.Hosts[0].State + "." + first.Hosts[1].State + "&details=" + first.Hosts[0].Revision + "." + first.Hosts[1].Revision
	same, _, _ := f.ask(t.Context(), gateway(true), have)
	assert.Equal(t, first.Revision, same.Revision)
	assert.Empty(t, same.Hosts)
	assert.Equal(t, first.HostNames, same.HostNames)

	taken += 1_000
	same, _, _ = f.ask(t.Context(), gateway(true), have)
	assert.Empty(t, same.Hosts, "too little to be worth a word")
	taken = 90_000
	more, _, _ := f.ask(t.Context(), gateway(true), have)
	assert.Equal(t, first.Revision, more.Revision, "no news by itself")
	require.Len(t, more.Hosts, 2, "but told when asked")
	assert.Nil(t, more.Hosts[1].Details)

	taken, free = 16_000, 1
	moved, _, _ := f.ask(t.Context(), gateway(true), have)
	assert.NotEqual(t, first.Revision, moved.Revision)
	require.Len(t, moved.Hosts, 1, "the held one has not changed")
	assert.Equal(t, 1, moved.Hosts[0].ForYou.Free)
	assert.Nil(t, moved.Hosts[0].Details)
}

func TestFleetHosts_RoutedNewsEndsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleetOfHosts()
		f.ready.Availability.SetBackend(domain.BackendState{})
		var mu sync.Mutex
		share := domain.FleetShare{Free: 2, Places: 3, ContextTotal: 1600}
		later := func(change func()) {
			time.Sleep(5 * time.Second)
			mu.Lock()
			defer mu.Unlock()
			change()
		}
		f.SetSharesFn(func(context.Context, []*domain.Endpoint) map[string]*domain.FleetShare {
			mu.Lock()
			defer mu.Unlock()
			return map[string]*domain.FleetShare{"ready": new(share)}
		})
		first, _, _ := f.ask(t.Context(), gateway(true), "?hosts=&states=")
		have := "?wait=20s&hosts=x&after=" + first.Revision + "&states=" + first.Hosts[0].State + "." + first.Hosts[1].State +
			"&details=" + first.Hosts[0].Revision + "." + first.Hosts[1].Revision
		go later(func() { share.ContextActive = 800 })
		quiet, _, took := f.ask(t.Context(), gateway(true), have)
		assert.Equal(t, 20*time.Second, took)
		require.Len(t, quiet.Hosts, 1, "it comes along in the end")
		assert.Equal(t, int64(800), quiet.Hosts[0].ForYou.ContextActive)

		go later(func() { share.Queued = 1 })
		_, _, took = f.ask(t.Context(), gateway(true), have)
		assert.LessOrEqual(t, took, 5*time.Second+fleetLook)
	})
}

// The cost of a look at 64 hosts with 20 models each, which a waiting caller causes with every
// change, and the size of an answer after one host has changed.
func BenchmarkFleetHosts_Routed(b *testing.B) {
	f := newFleetOfHosts()
	client := &domain.Client{Name: "gateway", Hosts: domain.HostView{Access: domain.HostsFull, Named: true}, Keychain: map[string]domain.ClientCredential{}}
	var endpoints []*domain.Endpoint
	for i := range domain.MaxFleetHosts {
		host := &domain.Endpoint{Name: "gpu-" + strconv.Itoa(100+i), URLString: "http://h" + strconv.Itoa(i), Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
		var models []domain.InstalledModel
		for j := range 20 {
			models = append(models, domain.InstalledModel{Name: "some-model-of-usual-length-" + strconv.Itoa(j), Context: 131072, Slots: 4})
		}
		host.Availability.SetInstalled(models)
		endpoints = append(endpoints, host)
		client.Keychain[host.Name] = domain.ClientCredential{}
	}
	f.repository = &mockStatusEndpointRepository{endpoints: endpoints}
	busy := 0
	f.SetSharesFn(func(_ context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
		shares := map[string]*domain.FleetShare{}
		for _, e := range endpoints {
			shares[e.Name] = &domain.FleetShare{Free: 4, Places: 4, ContextTotal: 262144}
		}
		shares["gpu-100"].Free -= busy
		return shares
	})
	var states, details []string
	for len(details) < domain.MaxFleetHosts {
		report, _, _ := f.ask(b.Context(), client, "?hosts=&states=&details="+strings.Join(details, "."))
		states = states[:0]
		for _, host := range report.Hosts {
			states = append(states, host.State)
			if host.Details != nil {
				details = append(details, host.Revision)
			}
		}
	}
	for name, have := range map[string]string{
		"one changed":        "?hosts=x&states=" + strings.Join(states, ".") + "&details=" + strings.Join(details, "."),
		"display, as before": "?hosts=x&details=" + strings.Join(details, "."),
	} {
		b.Run(name, func(b *testing.B) {
			busy = 1
			var size int
			for b.Loop() {
				_, body, _ := f.ask(b.Context(), client, have)
				size = len(body)
			}
			b.ReportMetric(float64(size), "bytes/report")
			busy = 0
		})
	}
}

// The header counts for all that is about hosts, not only for requests to a model.
func TestNamedHosts_Report(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	ctx := domain.WithNamedHosts(t.Context(), []string{"held", "other", "peer"})
	report, _, _ := f.ask(ctx, gateway(true), "?hosts=")
	require.Len(t, report.Hosts, 1)
	assert.Equal(t, "held", report.Hosts[0].Name)
}

// What a client with show_hosts: limited gets: its own share of each host and the models it may
// use, and nothing of the places of the host, of what runs there, or of the machine.
func TestFleetHosts_Limited(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	f.SetSharesFn(func(_ context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
		shares := map[string]*domain.FleetShare{}
		for _, e := range endpoints {
			shares[e.Name] = &domain.FleetShare{Free: 2, Places: 3, Overtake: []int{0, 1}, Queued: 5, ContextTotal: 160_000, ContextActive: 16_000}
		}
		return shares
	})
	limited := &domain.Client{Name: "gateway", Hosts: domain.HostView{Access: domain.HostsLimited},
		Keychain: map[string]domain.ClientCredential{"ready": {}, "held": {}}}

	report, body, _ := f.ask(t.Context(), limited, "?hosts=")
	require.Len(t, report.Hosts, 2, "the peer is not one of its hosts")
	for _, host := range report.Hosts {
		assert.Nil(t, host.Places, host.Name)
		assert.Empty(t, host.ComingModel, host.Name)
		assert.Empty(t, host.LoadedModels, host.Name)
		assert.Equal(t, "healthy", host.Status, host.Name)
		require.NotNil(t, host.ForYou, host.Name)
		assert.Equal(t, 3, host.ForYou.Places, host.Name)
		if host.Details != nil {
			assert.Nil(t, host.Details.Host, host.Name)
		}
	}
	for _, word := range []string{"secret", "card", "hardware", "overtake", "queued", "context_total", "context_active", "program", "1.4.5", "running", "max_active"} {
		assert.NotContains(t, body, word)
	}

	assert.Equal(t, "held", report.Hosts[0].Paused)
	assert.Zero(t, report.Hosts[0].ForYou.Free, "a held host has no place for it")
	ready := report.Hosts[1]
	assert.Equal(t, 2, ready.ForYou.Free)
	require.NotNil(t, ready.Details)
	require.Len(t, ready.Details.Models, 2)
	assert.Equal(t, "Big", ready.Details.Models[0].Model)
	assert.Equal(t, []string{"nick"}, ready.Details.Models[0].Aliases)
	assert.Zero(t, ready.Details.Models[0].Slots, "the room the host has is not for it")
	assert.Equal(t, "Small", ready.Details.Models[1].Model)
	assert.Equal(t, int64(4096), ready.Details.Models[1].Context)

	// The room that comes and goes is no news to it, so it does not ask again for nothing.
	have := "?hosts=" + string(report.HostsRevision) + "&details=" + report.Hosts[0].Revision + "." + ready.Revision
	f.running = 3
	f.setBackend(9<<30, nil)
	again, _, _ := f.ask(t.Context(), limited, have)
	assert.Empty(t, again.Hosts, "it has what it may see")
	assert.Equal(t, report.HostsRevision, again.HostsRevision)

	// Naming a host for a request is show_hosts: true, not this.
	assert.NotContains(t, body, "abilities")
}

// A caller that asks for the share gets what it may use of each host, and nothing else changes.
func TestFleetHosts_ShareAsked(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	f.SetSharesFn(func(_ context.Context, endpoints []*domain.Endpoint) map[string]*domain.FleetShare {
		shares := map[string]*domain.FleetShare{}
		for _, e := range endpoints {
			shares[e.Name] = &domain.FleetShare{Free: 2, Places: 3, Overtake: []int{0, 1}, Queued: 5, ContextTotal: 160_000, ContextActive: 16_000}
		}
		return shares
	})
	plain, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	assert.NotContains(t, body, "for_you", "nobody gets it who does not ask")

	report, body, _ := f.ask(t.Context(), gateway(true), "?hosts=&share=")
	require.Len(t, report.Hosts, 2)
	for _, host := range report.Hosts {
		require.NotNil(t, host.ForYou, host.Name)
		assert.Equal(t, 3, host.ForYou.Places, host.Name)
		assert.Equal(t, map[string]int{"held": 0, "ready": 2}[host.Name], host.ForYou.Free, host.Name)
	}
	assert.Empty(t, report.Abilities, "it is no caller that routes by host")
	assert.Empty(t, report.HostNames)
	assert.Equal(t, plain.Revision, report.Revision, "routing sees no change")
	assert.NotContains(t, body, "host_names")

	closed, closedBody, _ := f.ask(t.Context(), gateway(false), "?hosts=&share=")
	assert.Empty(t, closed.Hosts)
	assert.NotContains(t, closedBody, "for_you")

	limited, _, _ := f.ask(t.Context(), &domain.Client{Name: "gateway", Hosts: domain.HostView{Access: domain.HostsLimited},
		Keychain: map[string]domain.ClientCredential{"ready": {}}}, "?hosts=")
	require.Len(t, limited.Hosts, 1)
	assert.NotNil(t, limited.Hosts[0].ForYou, "one that sees only its share does not have to ask")
}

// The report itself says nothing of the room for one that sees only its own share, and says all
// of it to everybody else.
func TestLimitReport(t *testing.T) {
	t.Parallel()
	report := domain.FleetReport{Free: 6, Models: []domain.FleetModel{{
		ID: "Big", Step: domain.FleetStepLoaded, Free: 3, Places: 4, Overtake: []int{0, 1},
		Slots: domain.FleetSlots{Loaded: 2, Empty: 1}, Context: 4096,
	}}}
	for name, client := range map[string]*domain.Client{
		"no client keys": nil,
		"full":           {Hosts: domain.HostView{Access: domain.HostsFull, Named: true}},
	} {
		limitReport(&report, client)
		assert.Equal(t, 6, report.Free, name)
		assert.Equal(t, domain.FleetSlots{Loaded: 2, Empty: 1}, report.Models[0].Slots, name)
		assert.Equal(t, 3, report.Models[0].Free, name)
		assert.Equal(t, 4, report.Models[0].Places, name)
		assert.Equal(t, []int{0, 1}, report.Models[0].Overtake, name)
	}
	limit := &domain.Client{Hosts: domain.HostView{Access: domain.HostsLimited}}
	limitReport(&report, limit)
	assert.Zero(t, report.Free)
	assert.Zero(t, report.Models[0].Free)
	assert.Zero(t, report.Models[0].Places)
	assert.Nil(t, report.Models[0].Overtake)
	assert.Equal(t, domain.FleetSlots{}, report.Models[0].Slots)
	assert.Equal(t, "Big", report.Models[0].ID, "the names it may use stay")
	assert.Equal(t, domain.FleetStepLoaded, report.Models[0].Step)
	assert.Equal(t, int64(4096), report.Models[0].Context)
}
