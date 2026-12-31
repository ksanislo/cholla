package discovery

import (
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
	quiet   bool
}

func (r *recordingRequests) ExpectsNews(string) bool { return !r.quiet }

func (r *recordingRequests) NoteHostRequests(_ string, report domain.HostRequests) {
	r.reports = append(r.reports, report)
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
		TPS: seconds(21.5), PausedS: seconds(2), ReadS: seconds(2), Others: seconds(1.5),
	}}, report.Live, "write_s was left out, so it is unknown")
	require.Len(t, report.Ended, 2)
	assert.Equal(t, domain.HostRequest{
		ID: "b.1", Model: "M", State: "ended", Finish: "length", Prompt: number(100), Reused: number(0), Output: number(40),
		TPS: seconds(20), PausedS: seconds(0.5), ReadS: seconds(2), WriteS: seconds(2.5), Others: seconds(0),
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
