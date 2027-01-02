package discovery

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// contractRequests has every field that the contract names for GET /requests.
const contractRequests = `{"rev": 1798680005, "complete": true,
 "live": [{"id": "a.1", "model": "M", "client": "c", "rank": 5, "state": "paused", "at": 1798680000, "stream": true, "images": 0,
  "prompt_tokens": 90, "reused": 30, "reused_from": "ram", "read": 60, "output_tokens": 4, "tok_s": 21.5, "wait_s": 1.5, "paused_s": 2,
  "first_token_s": 3.5, "read_s": 2, "others_running": 1.5, "drafts": {"offered": 10, "accepted": 4}, "started": true}],
 "ended": [{"id": "b.1", "model": "M", "state": "ended", "at": 1798680000, "prompt_tokens": 100, "reused": 0, "output_tokens": 40, "tok_s": 20,
  "wait_s": 1, "paused_s": 0.5, "first_token_s": 3, "read_s": 2, "write_s": 2.5, "others_running": 0, "started": true, "ended_at": 1798680006, "finish": "length"},
  {"id": "c.1", "model": "M", "state": "ended", "at": 1798680000, "ended_at": 1798680006, "finish": "error", "error_code": "x"}]}`

type recordingRequests struct {
	reports []domain.HostRequests
	foreign []domain.HostRequest
	own     map[string]struct{}
	quiet   bool
}

func (r *recordingRequests) ExpectsNews(string) bool { return !r.quiet }

func (r *recordingRequests) OwnRequests(string) map[string]struct{} { return r.own }

func (r *recordingRequests) NoteHostRequests(_ string, report domain.HostRequests) []domain.LoweredRank {
	r.reports = append(r.reports, report)
	return nil
}

func (r *recordingRequests) NoteForeignRequests(_ string, rows []domain.HostRequest) {
	r.foreign = append(r.foreign, rows...)
}

func TestPollRequests_Contract(t *testing.T) {
	t.Parallel()
	fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M"}`, "/requests": contractRequests}}
	poller, _, _ := saguaroPoller(t, fake, config.EndpointConfig{})
	sink := &recordingRequests{quiet: true}
	poller.ReportRequests(sink)
	poller.pollAll(t.Context())
	assert.Zero(t, fake.asked["GET /requests"], "not asked while none of the requests are ours")

	sink.quiet = false
	poller.pollAll(t.Context())
	require.Len(t, sink.reports, 1)
	report := sink.reports[0]
	number, seconds := domain.Known[int64], domain.Known[float64]
	assert.Equal(t, []domain.HostRequest{{
		ID: "a.1", Model: "M", State: domain.HostPaused, ReusedFrom: "ram", Prompt: number(90), Reused: number(30), Output: number(4),
		TPS: seconds(21.5), PausedS: seconds(2), ReadS: seconds(2), Others: seconds(1.5), Rank: number(5), Stream: true, WaitS: seconds(1.5), FirstTokenS: seconds(3.5),
	}}, report.Live, "write_s was left out, so it is unknown")
	require.Len(t, report.Ended, 2)
	assert.Equal(t, domain.HostRequest{
		ID: "b.1", Model: "M", State: "ended", Finish: "length", Prompt: number(100), Reused: number(0), Output: number(40),
		TPS: seconds(20), PausedS: seconds(0.5), ReadS: seconds(2), WriteS: seconds(2.5), Others: seconds(0), WaitS: seconds(1), FirstTokenS: seconds(3),
	}, report.Ended[0])
	assert.Equal(t, domain.HostRequest{ID: "c.1", Model: "M", State: "ended", Finish: "error"}, report.Ended[1])
}

func TestPollRequests_AsksForNewOnes(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/requests" {
			_, _ = w.Write([]byte(`{"status":"ok","model":"M"}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		queries = append(queries, r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"rev":42,"live":[],"ended":[{"id":"x","state":"ended","output_tokens":"many"}]}`))
	}))
	t.Cleanup(server.Close)
	poller, _, endpoint := saguaroPoller(t, &fakeSaguaro{}, config.EndpointConfig{})
	endpoint.URLString = server.URL + "/base"
	sink := &recordingRequests{}
	poller.ReportRequests(sink)
	poller.pollRequests(t.Context(), endpoint)
	poller.pollRequests(t.Context(), endpoint)
	assert.Equal(t, []string{"", "after=42"}, queries)
	assert.False(t, sink.reports[0].Ended[0].Output.Known, "a field of another form is unknown")
}

// The overview counts the requests of others where the host tells of them, and each once:
// the rows of the first look may be older than the window, so they are left out.
func TestPollRequests_ForeignCountedOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/requests" {
			_, _ = w.Write([]byte(`{"status":"ok","model":"M"}`))
			return
		}
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"rev":42,"live":[],"ended":[{"id":"x","state":"ended","finish":"stop","prompt_tokens":10,"reused":0,"output_tokens":4}]}`))
	}))
	t.Cleanup(server.Close)
	poller, _, endpoint := saguaroPoller(t, &fakeSaguaro{}, config.EndpointConfig{})
	endpoint.URLString = server.URL
	sink := &recordingRequests{}
	poller.ReportRequests(sink)
	poller.pollRequests(t.Context(), endpoint)
	assert.Empty(t, sink.foreign, "the first look may bring rows too old to count")
	poller.pollRequests(t.Context(), endpoint)
	require.Len(t, sink.foreign, 1)
	assert.Equal(t, "x", sink.foreign[0].ID)
	assert.Equal(t, []string{"", "after=42"}, queries)
}

func TestPollRequests_OldSaguaro(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"no such path": "", "another answer": `[]`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeSaguaro{bodies: map[string]string{"/health": `{"status":"ok","model":"M"}`, "/v1/models": saguaroModels}}
			if body != "" {
				fake.bodies["/requests"] = body
			}
			poller, loaded, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
			sink := &recordingRequests{}
			poller.ReportRequests(sink)
			for range 3 {
				poller.pollAll(t.Context())
			}
			assert.Equal(t, 1, fake.asked["GET /requests"], "left alone for a while")
			assert.Empty(t, sink.reports)
			assert.Equal(t, []string{"M", "nick"}, loaded.loaded[endpoint.URLString], "all else works as before")
			assert.Empty(t, endpoint.Availability.Paused())
		})
	}
}

// A host that others fill says what their requests are worth, without one of ours there.
func TestPollRequests_RanksOfOthers(t *testing.T) {
	t.Parallel()
	capacity := func(extra string) string {
		return `{"format":1,"version":"1.4.5","model":"M","state":"ready","slots":{"total":2,"busy":2,"advised":2},"context":{"advised":100000},"queued":1,"paused":0` + extra + `}`
	}
	const live = `{"rev":1,"live":[{"id":"ours","rank":1,"stream":true},{"id":"x","rank":2,"stream":true},{"rank":5,"stream":false}],"ended":[]}`
	fake := &fakeSaguaro{bodies: map[string]string{"/capacity": capacity(`,"priority_range":[0,9]`), "/requests": live}}
	poller, _, endpoint := saguaroPoller(t, fake, config.EndpointConfig{})
	sink := &recordingRequests{quiet: true, own: map[string]struct{}{"ours": {}}}
	poller.ReportRequests(sink)
	poller.CountOwnRequests(func(string) int64 { return 1 })
	poller.pollAll(t.Context())
	require.EqualValues(t, 2, endpoint.Availability.Others())
	streamed, whole := endpoint.Availability.OtherRanks()
	assert.Equal(t, domain.RankCounts{2: 1}, streamed)
	assert.Equal(t, domain.RankCounts{5: 1}, whole)

	asked := fake.asked["GET /requests"]
	poller.CountOwnRequests(func(string) int64 { return 3 })
	poller.pollAll(t.Context())
	assert.Equal(t, asked, fake.asked["GET /requests"], "nobody else is there")
	streamed, _ = endpoint.Availability.OtherRanks()
	assert.Zero(t, streamed)

	fake.bodies["/capacity"] = capacity("")
	poller.CountOwnRequests(func(string) int64 { return 1 })
	poller.pollAll(t.Context())
	assert.Equal(t, asked, fake.asked["GET /requests"], "an older one lets no running answer wait")
}

// What others do with a model that is only kept for as long as it is used is learnt from the best
// source that the host has.
func TestPollRequests_WorkOfOthers(t *testing.T) {
	t.Parallel()
	progress := domain.NewRequestProgress(domain.RequestAbout{ID: "r"})
	progress.Attempt(&domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro}, "M")
	ours := progress.HostID()
	require.NotEmpty(t, ours)
	capacity := func(busy int, extra string) string {
		return fmt.Sprintf(`{"format":1,"version":"1.4.5","model":"M","state":"ready","slots":{"total":2,"busy":%d,"advised":2},"context":{"advised":100000}%s}`, busy, extra)
	}
	rows := func(live, ended string) string { return `{"rev":7,"live":[` + live + `],"ended":[` + ended + `]}` }
	row := func(id string) string { return `{"id":"` + id + `","model":"M"}` }
	for name, tt := range map[string]struct {
		capacity, before, requests string
		own                        int64
		want                       []string
		idle                       int
	}{
		"nothing":                       {capacity: capacity(0, ""), requests: rows("", "")},
		"one that runs":                 {capacity: capacity(1, ""), requests: rows(row("x"), ""), want: []string{"M"}},
		"one without a name":            {capacity: capacity(1, ""), requests: rows(`{"model":"M"}`, ""), want: []string{"M"}},
		"ours":                          {capacity: capacity(1, ""), requests: rows(row(ours), row(ours)), own: 1},
		"ours that we have left":        {capacity: capacity(1, ""), requests: rows(row(ours), "")},
		"one between two looks":         {capacity: capacity(0, `,"idle_s":1`), requests: rows("", row("x")), want: []string{"M"}},
		"one from before the first":     {capacity: capacity(0, `,"idle_s":1`), before: "-", requests: rows("", row("x"))},
		"without a list, one that runs": {capacity: capacity(2, ""), own: 1, want: []string{"*"}},
		"without a list, one that ran":  {capacity: capacity(0, `,"idle_s":1`), idle: 1},
		"without a list, ours":          {capacity: capacity(1, `,"idle_s":0`), own: 1},
		"a host that says nothing":      {capacity: capacity(0, "")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeSaguaro{bodies: map[string]string{"/capacity": tt.capacity}}
			if tt.requests != "" {
				fake.bodies["/requests"] = rows("", row("old"))
			}
			poller, loaded, _ := saguaroPoller(t, fake, config.EndpointConfig{})
			poller.ReportRequests(&recordingRequests{quiet: true})
			poller.CountOwnRequests(func(string) int64 { return tt.own })
			poller.pollAll(t.Context())
			assert.Empty(t, loaded.others, "only where it matters")
			assert.Empty(t, loaded.idle)
			loaded.watches = true
			if tt.before == "" && tt.requests != "" {
				poller.pollAll(t.Context())
				assert.Empty(t, loaded.others, "nobody knows when that was")
			}
			if tt.requests != "" {
				fake.bodies["/requests"] = tt.requests
			}
			poller.pollAll(t.Context())
			assert.Equal(t, tt.want, loaded.others)
			assert.Len(t, loaded.idle, tt.idle)
		})
	}
}
