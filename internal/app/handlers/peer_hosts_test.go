package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func modelBehind(name string, notLoaded bool, aliases ...string) domain.FleetHostModel {
	return domain.FleetHostModel{Model: name, Context: 4096, NotLoaded: notLoaded, Aliases: aliases}
}

func newPeerHostsApp() (app *Application, own, peer *domain.Endpoint) {
	own = &domain.Endpoint{Name: "gpu", URLString: "http://own", Status: domain.StatusHealthy, Availability: domain.NewAvailability(nil, false, 0)}
	peer = &domain.Endpoint{Name: "site", URLString: "http://site", Status: domain.StatusHealthy, Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	failed := modelBehind("Bad", true)
	failed.LoadFailed, failed.Params, failed.Size = true, "7B", 1<<30
	peer.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r", Hosts: []domain.FleetHost{
		{
			Name: "gpu", Type: "saguaro", Status: "healthy", Lists: listsInstalled, Revision: "a",
			Places:       &domain.EndpointLoad{Name: "gpu", Running: 1, Others: 1, MaxActive: 4},
			ForYou:       &domain.FleetShare{Places: 3, Free: 2, Queued: 1},
			LoadedModels: []domain.LoadedModelStatus{{Model: "Shared", InUse: true}},
			Details: &domain.FleetHostDetails{
				Host:   &domain.HostStatus{Program: "Saguaro", Version: "1.4.5", Hardware: &domain.Hardware{RAMTotal: 1 << 30}},
				Models: []domain.FleetHostModel{modelBehind("Shared", false, "nick"), failed},
			},
		},
		{Name: "loads", Type: "saguaro", Status: "offline", Paused: "loading", ComingModel: "Coming", Revision: "b", ForYou: &domain.FleetShare{Places: domain.FleetNoLimit, Free: domain.FleetNoLimit}},
	}})
	app = &Application{
		Config: config.DefaultConfig(), logger: &mockStyledLogger{}, statsCollector: &mockStatsCollector{},
		discoveryService: &mockDiscoveryServiceWithHealthy{endpoints: []*domain.Endpoint{own, peer}},
		repository:       &mockStatusEndpointRepository{endpoints: []*domain.Endpoint{own, peer}},
		modelRegistry:    &extrasRegistry{},
		modelsOnFn:       func(*domain.Endpoint) []balancer.ModelStatus { return nil },
	}
	app.liveNaming.Store(&modelNaming{quality: newQualityRanking(&config.ModelRanking{Tiers: []config.QualityTier{{Name: "top", Models: []string{"shared"}}}}, config.QualityConfig{})})
	return app, own, peer
}

func TestPeerHostStatuses(t *testing.T) {
	t.Parallel()
	app, _, peer := newPeerHostsApp()
	get := func(client *domain.Client) (hosts []PeerHostStatus, body string, etag string) {
		r := httptest.NewRequest(http.MethodGet, "/internal/status/endpoints", http.NoBody)
		w := httptest.NewRecorder()
		app.endpointsStatusHandler(w, r.WithContext(domain.WithClient(r.Context(), client)))
		var got EndpointStatusResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, len(got.Endpoints), got.TotalCount, "hosts behind a peer are no endpoints")
		for _, e := range got.Endpoints {
			assert.Equal(t, e.Name == peer.Name, e.Peer)
			if e.Name == peer.Name {
				hosts = e.Hosts
			} else {
				assert.Nil(t, e.Hosts)
			}
		}
		return hosts, w.Body.String(), w.Header().Get("ETag")
	}
	hosts, _, etag := get(nil)
	require.Len(t, hosts, 2)
	first := hosts[0]
	assert.Equal(t, []string{"gpu", "saguaro", "healthy"}, []string{first.Name, first.Type, first.Status})
	assert.Equal(t, "top", first.LoadedModels[0].Tier, "by the ranking here")
	assert.Equal(t, "1.4.5", first.Host.Version)
	require.Len(t, first.InstalledModels, 1)
	assert.Equal(t, "Bad", first.InstalledModels[0].Model)
	assert.Equal(t, int64(4), first.Places.MaxActive)
	// What may be used of it from here, and how much of that is taken.
	require.NotNil(t, first.Share)
	assert.Equal(t, &PeerHostShare{Places: 3, InUse: 1}, first.Share)
	assert.Nil(t, hosts[1].Share, "a host without places to count has none")
	assert.Equal(t, []string{"loading", "Coming"}, []string{hosts[1].Paused, hosts[1].ComingModel})
	assert.NotEqual(t, first.ID, hosts[1].ID)

	_, body, _ := get(&domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"site": {}}})
	assert.NotContains(t, body, "1.4.5", "a client is not told what is behind")
	assert.NotContains(t, body, `"hosts"`)

	said := peer.Availability.PeerHosts()
	moved := &domain.PeerHosts{At: said.At, Revision: said.Revision, Hosts: append([]domain.FleetHost(nil), said.Hosts...)}
	moved.Hosts[0].Places = &domain.EndpointLoad{Running: 2, MaxActive: 4}
	peer.Availability.SetPeerHosts(moved)
	_, _, changed := get(nil)
	assert.NotEqual(t, etag, changed, "the page must see it")

	peer.Availability.SetPeerHosts(&domain.PeerHosts{Revision: said.Revision, Hosts: said.Hosts})
	hosts, _, _ = get(nil)
	require.Len(t, hosts, 2)
	assert.Equal(t, "unknown", hosts[0].Status, "nothing was heard for a while")
	assert.Nil(t, hosts[0].LoadedModels)
	assert.Nil(t, hosts[0].Places)
	assert.Nil(t, hosts[0].Share, "nothing was heard about it lately")
	assert.Nil(t, hosts[0].Host.Hardware)
	assert.Equal(t, "1.4.5", hosts[0].Host.Version)
	assert.Empty(t, hosts[1].Paused)
}

// The numbers of a host behind a link are the gateway's own; where it says none, what our own
// requests through the link showed of the machine that answered stands in.
func TestPeerHostStatuses_Recent(t *testing.T) {
	t.Parallel()
	app, _, peer := newPeerHostsApp()
	log := stats.NewRequestLog()
	app.SetRequestLog(log)
	progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "t", Model: "Shared"}, domain.StickyAffinity{})
	progress.Attempt(peer, "Shared")
	progress.NotePeerAnswer("gpu", "Shared")
	progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Prompt: domain.Known[int64](100), Output: domain.Known[int64](10)})
	log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})

	get := func() []PeerHostStatus {
		r := httptest.NewRequest(http.MethodGet, "/internal/status/endpoints", http.NoBody)
		w := httptest.NewRecorder()
		app.endpointsStatusHandler(w, r)
		var got EndpointStatusResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		for _, e := range got.Endpoints {
			if e.Peer {
				return e.Hosts
			}
		}
		return nil
	}

	hosts := get()
	require.Len(t, hosts, 2)
	require.NotNil(t, hosts[0].Recent, "the machine that answered is the one named in the report")
	assert.Equal(t, 1, hosts[0].Recent.Turns)
	assert.Nil(t, hosts[1].Recent, "no request of ours went to the other one")

	said := peer.Availability.PeerHosts()
	said.Hosts[0].Recent = &domain.RecentPerf{Turns: 9}
	peer.Availability.SetPeerHosts(said)
	hosts = get()
	assert.Equal(t, 9, hosts[0].Recent.Turns, "what the gateway says stands over what we saw")
}

func TestModelCatalogue_HostsBehindPeers(t *testing.T) {
	t.Parallel()
	app, own, peer := newPeerHostsApp()
	listed := map[string]*domain.EndpointModels{
		own.URLString:  {Models: []*domain.ModelInfo{{Name: "own"}, {Name: "shared"}}},
		peer.URLString: {Models: []*domain.ModelInfo{{Name: "Shared"}, {Name: "nick"}}},
	}
	ids := map[string]string{own.URLString: "own-id", peer.URLString: "site-id"}
	endpoints := []*domain.Endpoint{own, peer}
	catalogue := app.modelCatalogue(t.Context(), listed, endpoints, ids, nil)

	type column struct{ name, via, viaID, lists string }
	var columns []column
	for _, h := range catalogue.Hosts {
		columns = append(columns, column{h.Name, h.Via, h.ViaID, h.Lists})
	}
	assert.Equal(t, []column{{"gpu", "", "", listsInstalled}, {"site", "", "", listsOffered}, {"gpu", "site", "site-id", listsInstalled}, {"loads", "site", "site-id", ""}}, columns)
	assert.NotEqual(t, catalogue.Hosts[0].ID, catalogue.Hosts[2].ID, "the name is the same, the host is not")

	marks := map[string][]ModelMark{}
	models := map[string]CatalogueModel{}
	for _, m := range catalogue.Models {
		require.Len(t, m.Marks, len(catalogue.Hosts))
		marks[m.Name], models[m.Name] = m.Marks[2:], m
	}
	unknown := ModelMark{State: modelUnknown}
	assert.Equal(t, map[string][]ModelMark{
		"shared": {{State: modelLoaded, Free: new(int64(2))}, unknown},
		"nick":   {{State: modelLoaded, Free: new(int64(2))}, unknown},
		"own":    {{State: modelAbsent}, unknown},
		"Bad":    {{State: modelInstalled, KeptAway: keptByFailedLoad}, unknown},
		"Coming": {{State: modelAbsent}, {State: modelLoading}},
	}, marks)
	assert.Equal(t, []string{"7B", "1.00 GB"}, []string{models["Bad"].Params, models["Bad"].Size})
	last := models["shared"].Hosts[len(models["shared"].Hosts)-1]
	assert.Equal(t, []any{catalogue.Hosts[2].ID, int64(4096)}, []any{last.ID, last.Context})

	client := &domain.Client{Name: "c", Keychain: map[string]domain.ClientCredential{"gpu": {}, "site": {}}}
	assert.Len(t, app.modelCatalogue(domain.WithClient(t.Context(), client), listed, endpoints, ids, nil).Hosts, 2)

	said := peer.Availability.PeerHosts()
	peer.Availability.SetPeerHosts(&domain.PeerHosts{Revision: said.Revision, Hosts: said.Hosts})
	catalogue = app.modelCatalogue(t.Context(), listed, endpoints, ids, nil)
	for _, m := range catalogue.Models {
		if m.Name == "shared" {
			assert.Equal(t, ModelMark{State: modelOffline}, m.Marks[2])
		}
	}
}

// Two Saguaros on one machine, behind one link: their names are free names, so each is its own
// host with its own row, and each counts what went to it alone.
func TestPeerHostStatuses_TwoSaguarosOfOneMachine(t *testing.T) {
	t.Parallel()
	app, _, peer := newPeerHostsApp()
	said := peer.Availability.PeerHosts()
	said.Hosts = []domain.FleetHost{
		{Name: "box-1", Type: "saguaro", Status: "healthy", Revision: "a"},
		{Name: "box-2", Type: "saguaro", Status: "healthy", Revision: "b"},
	}
	peer.Availability.SetPeerHosts(&domain.PeerHosts{At: time.Now(), Revision: "r", Hosts: said.Hosts})

	log := stats.NewRequestLog()
	app.SetRequestLog(log)
	for _, behind := range []string{"box-1", "box-2"} {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "t-" + behind, Model: "Shared"}, domain.StickyAffinity{})
		progress.Attempt(peer, "Shared")
		progress.NotePeerAnswer(behind, "Shared")
		progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Prompt: domain.Known[int64](100), Output: domain.Known[int64](10)})
		log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})
	}

	r := httptest.NewRequest(http.MethodGet, "/internal/status/endpoints", http.NoBody)
	w := httptest.NewRecorder()
	app.endpointsStatusHandler(w, r)
	var got EndpointStatusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	var hosts []PeerHostStatus
	for _, e := range got.Endpoints {
		if e.Peer {
			hosts = e.Hosts
		}
	}
	require.Len(t, hosts, 2, "two hosts, not one joined by their beginning")
	assert.Equal(t, []string{"box-1", "box-2"}, []string{hosts[0].Name, hosts[1].Name})
	assert.NotEqual(t, hosts[0].ID, hosts[1].ID)
	require.NotNil(t, hosts[0].Recent)
	require.NotNil(t, hosts[1].Recent)
	assert.Equal(t, 1, hosts[0].Recent.Turns, "each counted once")
	assert.Equal(t, 1, hosts[1].Recent.Turns)
}
