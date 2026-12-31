package balancer

import "sync"

// signal tells any number of waiting goroutines that something has changed.
type signal struct {
	ch chan struct{}
	mu sync.Mutex
}

// next returns a channel that is closed at the next change. Take it before looking at the
// state, or a change in between goes unnoticed.
func (s *signal) next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *signal) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
}
