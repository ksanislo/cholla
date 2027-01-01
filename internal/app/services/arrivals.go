package services

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// arrivalTime is how long a new connection gets to send its request before a stop no longer
// waits for it. Browsers open some ahead that never send any.
const arrivalTime = 500 * time.Millisecond

// arrivals knows the connections whose first request has not reached the handler yet. From the
// moment http.Server.Shutdown is called, net/http closes those without an answer, even if it has
// read the request already. So a stop has to let them arrive first.
type arrivals struct {
	waiting map[*arrival]struct{}
	mu      sync.Mutex
}

type arrival struct {
	at      time.Time
	arrived atomic.Bool
}

type arrivalKey struct{}

func (a *arrivals) watch(server *http.Server) {
	a.waiting = make(map[*arrival]struct{})
	byConn := sync.Map{} // for those that close without a request
	server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		c := &arrival{at: time.Now()}
		a.mu.Lock()
		a.waiting[c] = struct{}{}
		a.mu.Unlock()
		byConn.Store(conn, c)
		return context.WithValue(ctx, arrivalKey{}, c)
	}
	server.ConnState = func(conn net.Conn, state http.ConnState) {
		if state != http.StateClosed && state != http.StateHijacked {
			return
		}
		if c, ok := byConn.LoadAndDelete(conn); ok {
			a.done(c.(*arrival)) //nolint:forcetypeassert // only ever stored above
		}
	}
	handler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().Value(arrivalKey{}).(*arrival); ok {
			a.done(c)
		}
		handler.ServeHTTP(w, r)
	})
}

func (a *arrivals) done(c *arrival) {
	if c.arrived.Swap(true) {
		return
	}
	a.mu.Lock()
	delete(a.waiting, c)
	a.mu.Unlock()
}

// wait returns when all have arrived that may still be expected to. Nothing may be accepted any
// more by then.
func (a *arrivals) wait(ctx context.Context) {
	for a.expected() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Millisecond):
		}
	}
}

func (a *arrivals) expected() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for c := range a.waiting {
		if time.Since(c.at) < arrivalTime {
			return true
		}
	}
	return false
}
