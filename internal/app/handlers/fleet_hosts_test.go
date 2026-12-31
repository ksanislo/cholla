package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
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
	return &domain.Client{Name: "gateway", ShowHosts: show, Keychain: map[string]domain.ClientCredential{"ready": {}, "held": {}, "peer": {}}}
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

	nothing, body, _ := f.ask(t.Context(), &domain.Client{Name: "gateway", ShowHosts: true}, "?hosts=")
	assert.NotEmpty(t, nothing.HostsRevision)
	assert.Contains(t, body, `"hosts":[]`)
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
	client := &domain.Client{Name: "gateway", ShowHosts: true, Keychain: map[string]domain.ClientCredential{}}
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
