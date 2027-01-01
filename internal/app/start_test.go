package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingHost answers nothing useful until it is well. How it fails is what the test is about.
type failingHost struct {
	*httptest.Server
	well atomic.Bool
}

func newFailingHost(t *testing.T, model string, fail http.HandlerFunc) *failingHost {
	t.Helper()
	h := &failingHost{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.well.Load() {
			fail(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"`+model+`","object":"model"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *failingHost) endpoint(name string) string {
	return "\n      - {name: " + name + `, url: "` + h.URL + `", type: openai-compatible, check_interval: 1s, check_timeout: 900ms}`
}

func badGateway(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "restarting", http.StatusBadGateway)
}

func hangs(_ http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(30 * time.Second):
	}
}

// listsNot is well as far as its health goes, but has no list of its models.
func listsNot(health *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if health.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
			return
		}
		badGateway(w, r)
	}
}

// The fault: a linked gateway was being restarted, and for as long nobody here was listening,
// although the own host was fine.
func TestStart_OthersAreNoReasonToWait(t *testing.T) {
	var asked atomic.Int64
	one := newHost(t, "token-one")
	away, slow, odd := newFailingHost(t, "away", badGateway), newFailingHost(t, "slow", hangs), newFailingHost(t, "odd", listsNot(&asked))
	began := time.Now()
	g := startGateway(t, clientEntry("alice", aliceKey, "", "one", "away", "slow", "odd"), one.endpoint("one")+away.endpoint("away")+slow.endpoint("slow")+odd.endpoint("odd"))
	require.Less(t, time.Since(began), 2*time.Second, "the start takes no longer")
	status, name, _ := g.ask(aliceKey, "hello")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "one", name)

	began = time.Now()
	resp, err := g.openModel(aliceKey, "slow", "hello")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "nobody can say that there is no such model")
	assert.NotEmpty(t, resp.Header.Get("Retry-After"))
	assert.Less(t, time.Since(began), 8*time.Second)

	away.well.Store(true)
	slow.well.Store(true)
	for _, model := range []string{"away", "slow"} {
		g.eventually(model+" is used once it answers", func() bool {
			resp, err := g.openModel(aliceKey, model, "hello")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.NotEqual(t, http.StatusNotFound, resp.StatusCode)
			return resp.StatusCode == http.StatusOK
		})
	}
}

// A request that comes before any host is known is served as soon as one is.
func TestStart_BeforeAnyHostIsKnown(t *testing.T) {
	for _, model := range []string{"late", ""} {
		t.Run("model "+model, func(t *testing.T) {
			late := newFailingHost(t, "late", hangs)
			g := startGateway(t, clientEntry("alice", aliceKey, "", "late"), late.endpoint("late"))
			time.AfterFunc(time.Second, func() { late.well.Store(true) })
			resp, err := g.openModel(aliceKey, model, "hello")
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode, strings.TrimSpace(string(body)))

			resp, err = g.openModel(aliceKey, "never-heard-of", "hello")
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusNotFound, resp.StatusCode, "now everything is known")
		})
	}
}
