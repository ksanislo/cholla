package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// maxFleetWait bounds what a caller may ask for.
	maxFleetWait = 30 * time.Second

	// fleetGather is how long changes are collected before one report answers for them all.
	fleetGather = 75 * time.Millisecond

	// fleetLook is how often a waiting report looks at what changes without a request, such
	// as a loaded model, a hold or a host that went down.
	fleetLook = 500 * time.Millisecond

	// One caller needs one open request, and a second one while it restarts.
	maxFleetWaitsEach = 4
	maxFleetWaits     = 64
)

// processName makes revisions differ after a restart.
var processName = sync.OnceValue(rand.Text)

// revisionOf names what is said, such as a report.
func revisionOf(said any) string {
	h := sha256.New()
	h.Write([]byte(processName()))
	if err := json.NewEncoder(h).Encode(said); err != nil {
		return "" // it cannot be sent either
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// fleetWaits counts the callers that wait for a new report. The zero value is ready.
type fleetWaits struct {
	byCaller map[string]int
	closed   chan struct{}
	total    int
	mu       sync.Mutex
	isClosed bool
}

func (f *fleetWaits) closing() chan struct{} {
	if f.closed == nil {
		f.closed = make(chan struct{})
	}
	return f.closed
}

// begin takes a place among the waiting, or returns ok false when there is none left.
func (f *fleetWaits) begin(caller string) (closing <-chan struct{}, end func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.isClosed || f.total >= maxFleetWaits || f.byCaller[caller] >= maxFleetWaitsEach {
		return nil, nil, false
	}
	if f.byCaller == nil {
		f.byCaller = make(map[string]int)
	}
	f.byCaller[caller]++
	f.total++
	return f.closing(), func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.total--
		if f.byCaller[caller]--; f.byCaller[caller] == 0 {
			delete(f.byCaller, caller)
		}
	}, true
}

// CloseFleetWaits answers every caller that waits for a new report, for a shutdown.
func (a *Application) CloseFleetWaits() {
	f := &a.fleetWaits
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.isClosed {
		f.isClosed = true
		close(f.closing())
	}
}

// SetOccupancyFn wires in a channel that is closed when the next request begins or ends.
func (a *Application) SetOccupancyFn(fn func() <-chan struct{}) { a.occupancyFn = fn }

func (a *Application) nextOccupancy() <-chan struct{} {
	if a.occupancyFn == nil {
		return nil
	}
	return a.occupancyFn()
}

// fleetWait is how long the request may wait, below the server's own time limits.
func (a *Application) fleetWait(r *http.Request) time.Duration {
	wait, err := time.ParseDuration(r.URL.Query().Get("wait"))
	if err != nil {
		return 0
	}
	wait = min(wait, maxFleetWait)
	for _, limit := range []time.Duration{a.Config.Server.ReadTimeout, a.Config.Server.WriteTimeout} {
		if limit > 0 {
			wait = min(wait, limit*3/4)
		}
	}
	return wait
}

// awaitFleetReport returns nil when the caller has left.
func (a *Application) awaitFleetReport(r *http.Request) *domain.FleetReport {
	ctx, began := r.Context(), time.Now()
	changed := a.nextOccupancy()
	report, seen := a.fleetReport(ctx), seenHosts(r)
	hostsNews := a.addFleetHosts(ctx, report, seen)
	known, wait := r.URL.Query().Get("after"), a.fleetWait(r)
	if known == "" || known != report.Revision || wait <= 0 {
		return report
	}
	closing, end, ok := a.fleetWaits.begin(fleetCaller(ctx, r))
	if !ok {
		return report
	}
	defer end()

	timer, look := time.NewTimer(wait), time.NewTicker(fleetLook)
	defer timer.Stop()
	defer look.Stop()
	news := func() bool {
		return report.Revision != known || hostsNews && time.Since(began) >= hostsPace
	}
	for last := false; !news() && !last; {
		select {
		case <-ctx.Done():
			return nil
		case <-closing:
			last = true
		case <-timer.C:
			last = true
		case <-look.C:
		case <-changed:
			select {
			case <-time.After(fleetGather):
			case <-ctx.Done():
				return nil
			case <-closing:
				last = true
			}
		}
		changed = a.nextOccupancy()
		// Before the report, so that the caller counts nothing as included that is not.
		held := time.Since(began).Milliseconds()
		report = a.fleetReport(ctx)
		report.HeldMs = held
		hostsNews = a.addFleetHosts(ctx, report, seen)
	}
	return report
}

func fleetCaller(ctx context.Context, r *http.Request) string {
	if client := domain.ClientFrom(ctx); client != nil {
		return "client " + client.Name
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
