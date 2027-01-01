package services

import (
	"net"
	"net/http"
	"sync"
)

// silentConns knows the connections without a complete first request, such as those that browsers
// and connection pools keep ready. http.Server.Shutdown waits 5 seconds for them, which would make
// up most of the time that a restart takes, although from its beginning the server answers
// nothing that arrives on one. So they can be closed at once.
type silentConns struct {
	conns  map[net.Conn]struct{}
	mu     sync.Mutex
	closed bool
}

func newSilentConns() *silentConns { return &silentConns{conns: make(map[net.Conn]struct{})} }

// note is the ConnState hook of the server.
func (s *silentConns) note(conn net.Conn, state http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case state != http.StateNew:
		delete(s.conns, conn) // it has sent a request, or is gone
	case s.closed:
		_ = conn.Close() // accepted just before the listener was closed
	default:
		s.conns[conn] = struct{}{}
	}
}

// closeAll must not be called before the server is shutting down: until then a request that is
// just being read would still be answered.
func (s *silentConns) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close() // the server notices, and tells note
	}
}
