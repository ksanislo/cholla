package handlers

import (
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/core/domain"
)

// The overview's numbers belong to the endpoint: they are there for whoever may see request
// statistics, and gone for a client, for a linked gateway (whose hosts carry their own) and
// where nothing is known yet.
func TestEndpointsStatusHandler_Recent(t *testing.T) {
	t.Parallel()
	endpoints := []*domain.Endpoint{
		{Name: "box-1", Type: "saguaro", URLString: "http://box-1:8080", Status: domain.StatusHealthy, Priority: 1},
		{Name: "north", Type: "openai-compatible", URLString: "http://north:8080", Status: domain.StatusHealthy, Priority: 1, Peer: true},
	}
	app := &Application{
		repository:     &mockStatusEndpointRepository{endpoints: endpoints},
		statsCollector: &mockStatusStatsCollector{},
		modelRegistry:  &mockStatusModelRegistry{},
	}
	log := stats.NewRequestLog()
	app.SetRequestLog(log)

	get := func(client *domain.Client) []EndpointSummary {
		req := httptest.NewRequest(http.MethodGet, "/internal/status/endpoints", nil)
		if client != nil {
			req = req.WithContext(domain.WithClient(req.Context(), client))
		}
		w := httptest.NewRecorder()
		app.endpointsStatusHandler(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var resp EndpointStatusResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		return resp.Endpoints
	}

	byName := func(list []EndpointSummary) map[string]EndpointSummary {
		out := make(map[string]EndpointSummary, len(list))
		for _, e := range list {
			out[e.Name] = e
		}
		return out
	}

	assert.Nil(t, byName(get(nil))["box-1"].Recent, "nothing is known before any request")

	// The ETag is what the page polls against, so it has to move when the numbers move, or
	// the dashboard would go on showing the old ones. Nothing else about the answer changes
	// between the two looks.
	etag := func() string {
		w := httptest.NewRecorder()
		app.endpointsStatusHandler(w, httptest.NewRequest(http.MethodGet, "/internal/status/endpoints", nil))
		require.Equal(t, http.StatusOK, w.Code)
		return w.Header().Get("ETag")
	}
	quiet := etag()

	progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: "one", Model: "m"}, domain.StickyAffinity{})
	progress.Attempt(&domain.Endpoint{Name: "box-1"}, "m")
	progress.NoteAnswer(domain.AnswerFacts{End: domain.EndAnswer, Prompt: domain.Known[int64](100), Output: domain.Known[int64](10)})
	log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})

	assert.NotEqual(t, quiet, etag(), "the numbers that moved carry the ETag with them")
	own := byName(get(nil))
	require.NotNil(t, own["box-1"].Recent, "the numbers belong to the endpoint")
	assert.Equal(t, 1, own["box-1"].Recent.Turns)
	assert.Nil(t, own["box-1"].Recent.ReadTPS, "never 0 tok/s for not measured")
	assert.Nil(t, own["north"].Recent, "a linked gateway has no line of its own")
	assert.Nil(t, byName(get(&domain.Client{Name: "alice"}))["box-1"].Recent, "a client sees no request statistics of others")

	// The ETag moves when the numbers do, so the page keeps updating with the rhythm it has.
	empty, moving := fnv.New64a(), fnv.New64a()
	hashRecentPerf(empty, nil)
	hashRecentPerf(moving, &domain.RecentPerf{Turns: 2})
	assert.NotEqual(t, empty.Sum64(), moving.Sum64())
}
