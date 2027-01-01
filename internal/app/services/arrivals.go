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
// read the request already. So a stop has to let them arrive first. And for those that send nothing
// at all, Shutdown waits 5 seconds, so they are closed once it has begun.
//
// This is the only user of the server's ConnState and ConnContext, since a second one would
// replace it without a word.
type arrivals struct {
	waiting map[*arrival]struct{}
	mu      sync.Mutex
	closed  bool
}

type arrival struct {
	conn    net.Conn
	at      time.Time
	arrived atomic.Bool
	begun   bool // something has come in, under the lock of arrivals
}

type arrivalKey struct{}

func (a *arrivals) watch(server *http.Server) {
	a.waiting = make(map[*arrival]struct{})
	byConn := sync.Map{} // for those that close without a request
	server.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		c := &arrival{conn: conn, at: time.Now()}
		byConn.Store(conn, c)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closed {
			_ = conn.Close() // accepted just before the listener was closed
		}
		a.waiting[c] = struct{}{}
		return context.WithValue(ctx, arrivalKey{}, c)
	}
	server.ConnState = func(conn net.Conn, state http.ConnState) {
		switch state {
		case http.StateActive:
			if c, ok := byConn.Load(conn); ok {
				a.mu.Lock()
				c.(*arrival).begun = true //nolint:forcetypeassert // only ever stored above
				a.mu.Unlock()
			}
		case http.StateClosed, http.StateHijacked:
			if c, ok := byConn.LoadAndDelete(conn); ok {
				a.done(c.(*arrival)) //nolint:forcetypeassert // only ever stored above
			}
		case http.StateNew, http.StateIdle:
		}
	}
	server.RegisterOnShutdown(a.closeSilent)
	server.Handler = a.passing(server.Handler)
}

// passing notes that a request has reached the handler.
func (a *arrivals) passing(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// closeSilent must not be called before the server is shutting down: until then a request that is
// just coming in would still be answered.
func (a *arrivals) closeSilent() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	for c := range a.waiting {
		if !c.begun {
			_ = c.conn.Close() // the server notices, and tells ConnState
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
