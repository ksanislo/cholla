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
	for _, query := range []string{"?by=x", "?from=yesterday", "?step=1", "?step=5m", "?colour=red", "?from=2000-01-01T00:00:00Z"} {
		w = get(query)
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
	}
}
