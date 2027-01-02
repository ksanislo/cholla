package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/history"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// withHistory gives app a history in which a client called alice has one request.
func withHistory(app *Application) {
	log := stats.NewRequestLog()
	h := history.New(log, history.Place{}, func(string) bool { return true }, app.logger)
	app.SetHistory(h)
	log.KeepSettled()
	log.Refuse(domain.RequestAbout{Started: time.Now(), Client: "alice", Model: "m"}, domain.RefusedBusy)
}

func TestHistoryHandler_OnlyForTheOperator(t *testing.T) {
	t.Parallel()
	f, h := newClientFleet(t, true, nil)
	f.app.Config.Dashboard.Enabled = true
	f.app.mountDashboard()
	withHistory(f.app)
	here := func(r *http.Request) { r.RemoteAddr, r.Host = "127.0.0.1:5000", "localhost" }
	outside := func(r *http.Request) { r.RemoteAddr = "203.0.113.9:5000" }
	for key, want := range map[string]int{
		"": http.StatusUnauthorized, "wrong": http.StatusUnauthorized, aliceKey: http.StatusForbidden, bobKey: http.StatusForbidden,
	} {
		w := sendAs(h, "GET", historyPath+"?by=client", key, "", outside)
		assert.Equal(t, want, w.Code)
		assert.NotContains(t, w.Body.String(), "alice")
	}
	w := sendAs(h, "GET", historyPath+"?by=client", "", "", here)
	require.Equal(t, http.StatusOK, w.Code, "the dashboard may be opened from here")
	assert.Contains(t, w.Body.String(), `"client":"alice"`)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	w = sendAs(h, "GET", historyPath, aliceKey, "", here)
	assert.Equal(t, http.StatusForbidden, w.Code, "a key never has more rights for where it comes from")

	linked := httptest.NewRequest("GET", historyPath, nil)
	w = httptest.NewRecorder()
	f.app.historyHandler(w, linked.WithContext(domain.WithViaOlla(linked.Context())))
	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestHistoryHandler_Query(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, nil)
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.app.historyHandler(w, httptest.NewRequest("GET", historyPath+query, nil))
		return w
	}
	assert.Equal(t, http.StatusNotFound, get("").Code)
	withHistory(f.app)
	w := get("?by=client,rank&client=alice&step=3h&from=" + time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, constants.ContentTypeJSON, w.Header().Get(constants.HeaderContentType))
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.InDelta(t, 3*3600, got["step_s"], 0)
	assert.Len(t, got["groups"], 1)
	assert.Equal(t, []any{}, got["changes"])
	for _, query := range []string{"?by=x", "?from=yesterday", "?step=1", "?step=5m", "?colour=red", "?from=2000-01-01T00:00:00Z", "?by=host,host", "?by=host&by=task", "?host=a&host=b"} {
		w = get(query)
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
	}
}

// An image on any page that somebody opens here would be a question, without an Origin.
func TestStatistics_NotForPagesOfOtherSites(t *testing.T) {
	t.Parallel()
	const viewerKey = "viewer-key-0123456789"
	f, _ := newClientFleet(t, true, nil)
	f.app.Config.Dashboard.Enabled = true
	f.app.Config.Dashboard.ViewerKeyFile = writeKey(t, viewerKey)
	f.app.mountDashboard()
	withHistory(f.app)
	mux := http.NewServeMux()
	f.app.routeRegistry.WireUp(mux)
	clients, err := security.NewClientRegistry(f.app.Config)
	require.NoError(t, err)
	f.app.SetMembers(&Members{Config: f.app.Config, Clients: clients})
	h := f.app.RequireClientKey(mux)
	for site, allowed := range map[string]bool{"": true, "none": true, "same-origin": true, "same-site": false, "cross-site": false} {
		from := func(r *http.Request) {
			r.RemoteAddr, r.Host = "127.0.0.1:5000", "localhost"
			if site != "" {
				r.Header.Set("Sec-Fetch-Site", site)
			}
		}
		proxied := func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.9")
			r.Header.Set(constants.HeaderXOllaViewerKey, viewerKey)
		}
		for _, path := range []string{historyPath, "/internal/stats/requests", "/internal/stats/queue"} {
			assert.Equal(t, allowed, sendAs(h, "GET", path, "", "", from).Code == http.StatusOK, "%s %s", site, path)
			assert.Equal(t, allowed, sendAs(h, "GET", path, "", "", from, proxied).Code == http.StatusOK, "%s %s with the viewer key", site, path)
		}
		for _, who := range []func(*http.Request){func(*http.Request) {}, proxied} {
			assert.Equal(t, http.StatusTemporaryRedirect, sendAs(h, "GET", "/internal/ui", "", "", from, who).Code, "%s, without the slash", site)
		}
		// 503 is from a build without the page.
		for _, path := range []string{"/", "/internal/ui/"} {
			assert.Contains(t, []int{200, 503}, sendAs(h, "GET", path, "", "", from).Code, "%s %s", site, path)
			assert.Contains(t, []int{200, 503}, sendAs(h, "GET", path, "", "", from, proxied).Code, "%s %s with the viewer key", site, path)
		}
	}

	// Also where no keys are in use and everybody may read the statistics.
	r := httptest.NewRequest("GET", historyPath, nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	f.app.historyHandler(w, r)
	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestHistoryHandler_Busy(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, nil)
	withHistory(f.app)
	f.app.history.EndQuestions()
	f.app.history.EndQuestions()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", historyPath+"?by=model", nil)
	f.app.historyHandler(w, r)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
}

// Two endpoints of one machine behind one link are two rows, each naming the one that answered.
func TestHistoryHandler_TheEndpointBehindALink(t *testing.T) {
	t.Parallel()
	f, _ := newClientFleet(t, true, nil)
	log := stats.NewRequestLog()
	f.app.SetHistory(history.New(log, history.Place{}, func(string) bool { return true }, f.app.logger))
	log.KeepSettled()
	for _, behind := range []string{"box-a", "box-a", "box-b", ""} {
		done := log.Begin(domain.RequestAbout{Started: time.Now(), ID: behind, Client: "alice", Model: "m", Task: "voice"}, domain.StickyAffinity{})
		done.Attempt(&domain.Endpoint{Name: "north", Peer: true}, "m")
		done.NotePeerAnswer(behind, "m")
		log.Finish(done, domain.RequestOutcome{Status: http.StatusOK})
	}

	type row struct {
		Host   *string `json:"host"`
		Behind *string `json:"behind"`
		Count  int64   `json:"count"`
	}
	ask := func(by string) []row {
		w := httptest.NewRecorder()
		f.app.historyHandler(w, httptest.NewRequest("GET", historyPath+"?by="+by, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got struct {
			Groups []row `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got.Groups
	}

	groups := ask("host")
	require.Len(t, groups, 3, "the two endpoints behind the link, and the link where nothing behind it was said")
	var counted int64
	var named []string
	for _, g := range groups {
		counted += g.Count
		require.NotNil(t, g.Host)
		if g.Behind != nil {
			named = append(named, *g.Behind)
		}
	}
	assert.ElementsMatch(t, []string{"box-a", "box-b"}, named)
	assert.EqualValues(t, 4, counted, "an endpoint is counted where it answered, and never the link")

	withoutHost := ask("task")
	require.Len(t, withoutHost, 1)
	assert.EqualValues(t, 4, withoutHost[0].Count)
	assert.Nil(t, withoutHost[0].Behind, "a question that does not name the host says nothing of it")
	assert.Nil(t, withoutHost[0].Host)
}

// The history of requests keeps the name as the record keeps it: one model, one name, in the
// spelling of the host that answered, for the groups written from then on.
func TestHistoryHandler_ModelSpelling(t *testing.T) {
	t.Parallel()
	app := &Application{logger: &mockStyledLogger{}}
	log := stats.NewRequestLog()
	app.SetHistory(history.New(log, history.Place{}, func(string) bool { return true }, app.logger))
	log.KeepSettled()
	ep := &domain.Endpoint{Name: "s"}
	ep.Availability = domain.NewAvailability(nil, false, 0)
	ep.Availability.SetInstalled([]domain.InstalledModel{{Name: "Qwen4-35B-A3B-UD-Q4_K_XL", Aliases: []string{"qwen4"}}})
	for _, asked := range []string{"qwen4-35b-a3b-ud-q4_k_xl", "qwen4"} {
		progress := log.Begin(domain.RequestAbout{Started: time.Now(), ID: asked, Model: asked}, domain.StickyAffinity{})
		progress.Attempt(ep, asked)
		log.Finish(progress, domain.RequestOutcome{Status: http.StatusOK})
	}
	from := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	w := httptest.NewRecorder()
	app.historyHandler(w, httptest.NewRequest(http.MethodGet, historyPath+"?by=model&from="+from, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got history.Answer
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.Groups, 1)
	require.NotNil(t, got.Groups[0].Model)
	assert.Equal(t, "Qwen4-35B-A3B-UD-Q4_K_XL", *got.Groups[0].Model)
}
