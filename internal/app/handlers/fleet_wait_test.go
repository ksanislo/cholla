package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

type waitingApp struct {
	*Application
	free   atomic.Int64
	mu     sync.Mutex
	change chan struct{}
}

func newWaitingApp() *waitingApp {
	w := &waitingApp{change: make(chan struct{})}
	w.Application = &Application{Config: config.DefaultConfig(), logger: &mockStyledLogger{}, discoveryService: &mockDiscoveryServiceWithHealthy{}}
	w.SetFleetFn(func(context.Context, []*domain.Endpoint, []balancer.FleetOffer) domain.FleetReport {
		return domain.FleetReport{Free: int(w.free.Load()), Available: true}
	})
	w.SetOccupancyFn(func() <-chan struct{} {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.change
	})
	return w
}

func (w *waitingApp) occupy() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.change)
	w.change = make(chan struct{})
}

func (w *waitingApp) ask(ctx context.Context, query string) (report domain.FleetReport, took time.Duration) {
	rec, start := httptest.NewRecorder(), time.Now()
	w.fleetHandler(rec, httptest.NewRequest(http.MethodGet, domain.FleetPath+query, http.NoBody).WithContext(ctx))
	_ = json.Unmarshal(rec.Body.Bytes(), &report)
	return report, time.Since(start)
}

func TestFleetHandler_WaitsForChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newWaitingApp()
		app.Config.Server.ReadTimeout = 30 * time.Second
		first, took := app.ask(t.Context(), "?wait=20s")
		require.NotEmpty(t, first.Revision)
		assert.Zero(t, took, "nothing to wait for without a revision")
		_, took = app.ask(t.Context(), "?wait=20s&after=other")
		assert.Zero(t, took)
		query := "?wait=20s&after=" + first.Revision

		same, took := app.ask(t.Context(), query)
		assert.Equal(t, 20*time.Second, took)
		assert.Equal(t, first.Revision, same.Revision)
		assert.Equal(t, int64(20_000), same.HeldMs)
		_, took = app.ask(t.Context(), "?wait=2h&after="+first.Revision)
		assert.Equal(t, app.Config.Server.ReadTimeout*3/4, took, "below the server's own limit")

		// A burst makes one report, and one that changes nothing for the caller makes none.
		go func() {
			time.Sleep(time.Second)
			app.occupy()
			time.Sleep(1100 * time.Millisecond)
			for range 5 {
				app.free.Add(1)
				app.occupy()
				time.Sleep(10 * time.Millisecond)
			}
		}()
		report, took := app.ask(t.Context(), query)
		assert.Equal(t, 5, report.Free)
		assert.Equal(t, 2100*time.Millisecond+fleetGather, took)
		assert.Equal(t, took.Milliseconds(), report.HeldMs)

		// What changes without a request is found by looking.
		go func() {
			time.Sleep(700 * time.Millisecond)
			app.free.Store(9)
		}()
		_, took = app.ask(t.Context(), "?wait=20s&after="+report.Revision)
		assert.Equal(t, time.Second, took)
	})
}

func TestFleetHandler_WaitsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newWaitingApp()
		first, _ := app.ask(t.Context(), "")
		query := "?wait=20s&after=" + first.Revision
		as := func(name string) context.Context { return domain.WithClient(t.Context(), &domain.Client{Name: name}) }

		leaving, leave := context.WithCancel(as("a"))
		var wg sync.WaitGroup
		took := make([]time.Duration, maxFleetWaitsEach)
		for i := range took {
			ctx := as("a")
			if i == 0 {
				ctx = leaving
			}
			wg.Go(func() { _, took[i] = app.ask(ctx, query) })
		}
		synctest.Wait()
		_, over := app.ask(as("a"), query)
		assert.Zero(t, over, "one too many for this caller")
		leave()
		synctest.Wait()
		wg.Go(func() {
			_, d := app.ask(as("b"), query)
			assert.Equal(t, time.Second, d, "another caller has places of its own")
		})
		time.Sleep(time.Second)
		app.CloseFleetWaits()
		app.CloseFleetWaits()
		wg.Wait()
		assert.Equal(t, []time.Duration{0, time.Second, time.Second, time.Second}, took)
		assert.Zero(t, app.fleetWaits.total)
		assert.Empty(t, app.fleetWaits.byCaller)
		_, after := app.ask(as("c"), query)
		assert.Zero(t, after, "nobody waits during a shutdown")
	})
}
