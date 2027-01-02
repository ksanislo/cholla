package discovery

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestPeerHosts_KeepsWhatItHas(t *testing.T) {
	t.Parallel()
	answers := []string{
		`{"version":1,"hosts_revision":"h1","hosts":[{"name":"a","status":"healthy","revision":"d1","details":{"host":{"version":"1.4.5"}}},{"name":"b","revision":"d2"}]}`,
		`{"version":1,"hosts_revision":"h2","hosts":[{"name":"a","status":"offline","revision":"d1"},{"name":"b","revision":"d2","details":{"models":[{"model":"m"}]}}]}`,
		`{"version":1,"hosts_revision":"h2"}`,
		`{"version":1}`,
		`{"version":1,"hosts_revision":"h9"}`,
		`{"version":1,"hosts_revision":"h2","hosts":[]}`,
		`{"version":1}`,
	}
	var asked atomic.Int64
	queries := make(chan string, len(answers))
	poller, endpoint := watchedPeer(t, func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.RawQuery
		_, _ = w.Write([]byte(answers[asked.Add(1)-1]))
	})
	next := func() (string, *domain.PeerHosts) {
		report, err := poller.awaitFleet(t.Context(), endpoint, "r", time.Second)
		require.NoError(t, err)
		notePeerHosts(endpoint, report)
		return strings.TrimSuffix(strings.TrimPrefix(<-queries, "after=r&"), "&wait=1s"), endpoint.Availability.PeerHosts()
	}
	query, got := next()
	assert.Equal(t, "hosts=&share=", query, "it asks for what it may use of each host")
	require.Len(t, got.Hosts, 2)
	query, got = next()
	assert.Equal(t, "details=d1&hosts=h1&share=", query, "the details of b are still to come")
	assert.Equal(t, "offline", got.Hosts[0].Status)
	assert.Equal(t, "1.4.5", got.Hosts[0].Details.Host.Version, "from the report before")
	assert.Equal(t, "m", got.Hosts[1].Details.Models[0].Model)
	query, same := next()
	assert.Equal(t, "details=d1.d2&hosts=h2&share=", query)
	assert.Equal(t, got.Hosts, same.Hosts)
	assert.False(t, same.At.Before(got.At))
	require.NoError(t, poller.poll(t.Context(), endpoint))
	assert.Empty(t, <-queries, "routing does not wait for the hosts")
	assert.Same(t, same, endpoint.Availability.PeerHosts())
	_, got = next()
	assert.Nil(t, got, "it has to tell everything again")
	_, got = next()
	assert.Empty(t, got.Hosts)
	assert.NotNil(t, got)
	_, got = next()
	assert.Nil(t, got, "an older one, or one that does not show them")
}

// The peer sends the details of a host until it hears that they have come.
func TestPeerHosts_DroppedOnesAreNotAskedForAgain(t *testing.T) {
	t.Parallel()
	endpoint := &domain.Endpoint{Peer: true, LoadedModelsURLString: "http://peer.example/olla/fleet", Availability: domain.NewAvailability(nil, false, 0)}
	hear := func(text string) string {
		report, err := parseFleet([]byte(`{"version":1,"hosts_revision":"h",`+text+`}`), http.StatusOK)
		require.NoError(t, err)
		notePeerHosts(endpoint, report)
		address, err := fleetHostsURL(endpoint, nil)
		require.NoError(t, err)
		return address
	}
	assert.Contains(t, hear(`"hosts":[{"name":"a","revision":"d1","details":{}},{"name":"a\u0000","revision":"d2","details":{}},
		{"name":7,"revision":"d3","details":{}},{"name":"b","revision":"d4"},{"name":"c","revision":"a&b"},{"revision":5}]`), "details=d2.d3.d1&")
	assert.Contains(t, hear(`"free":1`), "details=d2.d3.d1&", "still so after a report without hosts")
	// The name is free now, and the details that were dropped are needed after all.
	assert.Contains(t, hear(`"hosts":[{"name":"a\u0000","revision":"d2"}]`), "details=&")
	assert.Contains(t, hear(`"hosts":[{"name":"a\u0000","revision":"d2","details":{}}]`), "details=d2&")
}

// The report of a peer is what folds the name of its answers: the names of the models that
// its hosts list, with their aliases, and those they say they have loaded.
func TestPeerNames_FromTheReport(t *testing.T) {
	t.Parallel()
	endpoint := &domain.Endpoint{Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	hear := func(text string) {
		report, err := parseFleet([]byte(`{"version":1,"hosts_revision":"h",`+text+`}`), http.StatusOK)
		require.NoError(t, err)
		notePeerHosts(endpoint, report)
	}
	hear(`"hosts":[
		{"name":"a","status":"healthy","revision":"d1","details":{"models":[{"model":"Qwen4-35B-A3B-UD-Q4_K_XL","aliases":["qwen4"]}]}},
		{"name":"b","status":"healthy","revision":"d2","loaded_models":[{"model":"Big"}]}]`)
	names := endpoint.Availability.PeerNames
	assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", names("a").Of("qwen4"), "an alias the host lists")
	assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", names("a").Of("qwen4-35b-a3b-ud-q4_k_xl"), "another case of a listed name")
	assert.Equal(t, "Big", names("b").Of("big"), "what the other host says it has loaded")
	assert.Equal(t, "qwen4", names("b").Of("qwen4"), "the host that answered lists its own models, and folds by those")
	assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", names("").Of("qwen4"), "the peer does not say which machine answered")
	assert.Equal(t, "other-model", names("a").Of("other-model"), "a name that no host knows stays as it is")

	hear(`"hosts":[{"name":"a","status":"healthy","revision":"d9"}]`)
	assert.Equal(t, "qwen4", endpoint.Availability.PeerNames("a").Of("qwen4"), "a host that names no model folds nothing")
}

func TestPeerHosts_AreBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 5000)
	models, loaded := make([]map[string]any, 0, 500), make([]map[string]any, 0, 500)
	for i := range 500 {
		models = append(models, map[string]any{"model": "m" + strconv.Itoa(i), "aliases": strings.Split(strings.Repeat("a,", 99), ","), "slots": -4, "context": 1 << 50, "error": map[string]any{"message": long}})
		loaded = append(loaded, map[string]any{"model": "m" + strconv.Itoa(i)})
	}
	hosts := []any{
		map[string]any{
			"name": "a\u202e\x1b[31m\n<b>", "type": long, "status": "<script>", "paused": "x\x00y", "revision": "r1", "lists": "all", "loaded_models": loaded,
			"places": map[string]any{"name": "other", "running": -1, "max_active": 1 << 40},
			"recent": map[string]any{
				"window_s": -5, "turns": 1 << 40, "turns_per_min": 1e300, "read_tps": -1, "write_tps": 50, "total_write_tps": 1e300,
				"last": map[string]any{"read_tps": 1e300, "write_tps": nil, "at": "2026-05-04T03:02:01Z"},
			},
			"details": map[string]any{"models": models, "host": map[string]any{
				"program": long, "version_differs": true, "priority_range": []int{1, 2, 3}, "load": map[string]any{"share": 7, "eta_s": 1e300},
				"hardware": map[string]any{"ram_total": -1, "cards": make([]struct{}, 99)},
			}},
		},
		map[string]any{"name": "a\u202e\x1b[31m\n<b>", "revision": "r1"},
		map[string]any{"name": "", "revision": "r1"},
		map[string]any{"name": "b", "revision": "a&b"},
		map[string]any{"name": "c", "revision": long},
		map[string]any{"name": 7, "revision": "r1"},
		"no host",
	}
	for i := range 200 {
		hosts = append(hosts, map[string]any{"name": "h" + strconv.Itoa(i), "revision": "r"})
	}
	body, err := json.Marshal(map[string]any{"version": 1, "free": 3, "hosts_revision": "r", "hosts": hosts})
	require.NoError(t, err)
	report, err := parseFleet(body, http.StatusOK)
	require.NoError(t, err)
	assert.Equal(t, 3, report.Free, "routing gets its part whatever the hosts are")
	endpoint := &domain.Endpoint{Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	notePeerHosts(endpoint, report)

	got := endpoint.Availability.PeerHosts().Hosts
	assert.LessOrEqual(t, len(got), domain.MaxFleetHosts)
	first := got[0]
	assert.Equal(t, "a  [31m <b>", first.Name)
	assert.Equal(t, "h0", got[1].Name, "the others are of no use")
	assert.Equal(t, []string{"unknown", "x y", ""}, []string{first.Status, first.Paused, first.Lists})
	assert.LessOrEqual(t, len(first.Type), maxHoldNote+3)
	assert.Equal(t, &domain.EndpointLoad{Name: first.Name, MaxActive: maxPeerCount}, first.Places)
	require.NotNil(t, first.Recent, "the numbers of a peer's host are bounded, not dropped")
	assert.Zero(t, first.Recent.WindowS)
	assert.Equal(t, maxPeerCount, first.Recent.Turns)
	assert.InDelta(t, float64(maxPeerCount), first.Recent.TurnsPerMin, 0)
	require.NotNil(t, first.Recent.ReadTPS)
	assert.Zero(t, *first.Recent.ReadTPS)
	require.NotNil(t, first.Recent.WriteTPS)
	assert.InDelta(t, 50, *first.Recent.WriteTPS, 0)
	require.NotNil(t, first.Recent.TotalWriteTPS)
	assert.InDelta(t, float64(maxPeerCount), *first.Recent.TotalWriteTPS, 0)
	require.NotNil(t, first.Recent.Last)
	assert.True(t, first.Recent.Last.ReadTPS.Known)
	assert.InDelta(t, float64(maxPeerCount), first.Recent.Last.ReadTPS.Value, 0)
	assert.False(t, first.Recent.Last.WriteTPS.Known, "null stands for not measured")
	assert.Equal(t, time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC), first.Recent.Last.At)
	assert.Len(t, first.LoadedModels, maxPeerLoaded)
	assert.Len(t, first.Details.Models, domain.MaxFleetHostModels)
	model := first.Details.Models[0]
	assert.Len(t, model.Aliases, maxPeerAliases)
	assert.Zero(t, model.Slots)
	assert.Equal(t, int64(maxPeerContext), model.Context)
	assert.LessOrEqual(t, len(model.Error.Message), maxHoldNote+3)
	host := first.Details.Host
	assert.LessOrEqual(t, len(host.Program), maxHoldNote+3)
	assert.False(t, host.VersionDiffers)
	assert.Nil(t, host.PriorityRange)
	assert.InDelta(t, 1, *host.Load.Share, 0)
	assert.InDelta(t, maxPeerSeconds, host.Load.ETAS, 0)
	assert.Zero(t, host.Hardware.RAMTotal)
	assert.Len(t, host.Hardware.Cards, maxPeerCards)

	for _, odd := range []string{`"none"`, `null`, `{"a":1}`, `7`} {
		report, err := parseFleet([]byte(`{"version":1,"free":3,"hosts_revision":"r","hosts":`+odd+`}`), http.StatusOK)
		require.NoError(t, err, odd)
		assert.Equal(t, 3, report.Free)
		notePeerHosts(endpoint, report)
	}
	for _, odd := range []string{`5`, `null`, `{"a":1}`, `[]`} {
		report, err := parseFleet([]byte(`{"version":1,"free":3,"hosts_revision":`+odd+`,"hosts":[]}`), http.StatusOK)
		require.NoError(t, err, odd)
		assert.Equal(t, 3, report.Free)
		assert.Empty(t, report.HostsRevision, odd)
	}
}

// What may be used of a host from here is kept for display, and bounded as the rest is.
func TestPeerHosts_ShareIsKept(t *testing.T) {
	t.Parallel()
	endpoint := &domain.Endpoint{Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	report, err := parseFleet([]byte(`{"version":1,"hosts_revision":"r","hosts":[
		{"name":"a","revision":"d1","for_you":{"places":3,"free":2,"queued":4,"overtake":[1,2],"context_total":100,"context_active":10}},
		{"name":"b","revision":"d2","for_you":{"places":`+strconv.Itoa(1<<40)+`,"free":-7,"queued":`+strconv.Itoa(1<<40)+`,"context_total":-1}}]}`), http.StatusOK)
	require.NoError(t, err)
	notePeerHosts(endpoint, report)

	got := endpoint.Availability.PeerHosts().Hosts
	require.Len(t, got, 2)
	assert.Equal(t, &domain.FleetShare{Places: 3, Free: 2, Queued: 4, ContextTotal: 100, ContextActive: 10}, got[0].ForYou,
		"what a host would take over its fullness is not for display")
	assert.Equal(t, &domain.FleetShare{Places: maxPeerCount, Queued: maxPeerCount}, got[1].ForYou)
	assert.Empty(t, got[0].State)
}

// A peer whose only host is held answers 503 and gets no requests, but still tells of it.
func TestPeerHosts_WhilePeerServesNothing(t *testing.T) {
	t.Parallel()
	var broken atomic.Bool
	poller, endpoint := watchedPeer(t, func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"version":1,"hosts_revision":"h","hosts":[{"name":"a","paused":"held","revision":"d"}]}`))
	})
	sink := &fleetSink{reports: make(chan string, 9), asOf: make(chan time.Time, 9), stale: make(chan struct{}, 9)}
	poller.sink = sink
	endpoint.Status = domain.StatusOffline
	require.NoError(t, poller.repo.UpdateEndpoint(t.Context(), endpoint))
	poller.pollAll(t.Context())
	poller.looking.Wait()
	got := endpoint.Availability.PeerHosts()
	require.NotNil(t, got)
	assert.Equal(t, "held", got.Hosts[0].Paused)
	assert.True(t, got.Current(time.Now()))
	assert.Empty(t, sink.reports, "routing is not told")

	broken.Store(true)
	poller.pollAll(t.Context())
	poller.looking.Wait()
	assert.True(t, endpoint.Availability.PeerHosts().Current(time.Now()), "not asked again so soon")
	clear(poller.looked)
	poller.pollAll(t.Context())
	poller.looking.Wait()
	assert.False(t, endpoint.Availability.PeerHosts().Current(time.Now()))
}

// A last speed is only worth its age, so a peer that names a time this program has never seen
// gets no last speed at all, rather than an age of 205000d or of none.
func TestPeerHosts_LastSpeedWithoutAUsefulTime(t *testing.T) {
	t.Parallel()
	perf := func(at time.Time) *domain.RecentPerf {
		return cleanRecentPerf(&domain.RecentPerf{
			WindowS: 300, Turns: 2,
			Last: &domain.RecentLast{ReadTPS: domain.Known(48.0), At: at},
		})
	}
	assert.NotNil(t, perf(time.Now().Add(-time.Minute)).Last, "a time from a minute ago stands")
	assert.NotNil(t, perf(time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)).Last)
	assert.Nil(t, perf(time.Time{}).Last, "the year 1 would read as 205000d ago")
	assert.Nil(t, perf(time.Now().Add(time.Hour)).Last, "a time the clock has not reached would read as 0s ago")
}
