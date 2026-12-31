package core

import (
	"errors"
	"io"
	"net/http"
	"sync"
)

var errSendStopped = errors.New("the request is no longer sent")

// watchedSend tells for certain whether a request's body was sent only in part. That holds
// when its end was never handed to the transport. The other way round nothing is known: what
// the transport has may or may not have arrived.
type watchedSend struct {
	mu       sync.Mutex
	finished bool // in one of the transport's tries
	stopped  bool
}

type watchedBody struct {
	io.ReadCloser
	send *watchedSend
	left int64
}

// watchSend replaces the body of req, whose length must be known.
func watchSend(req *http.Request) *watchedSend {
	s := &watchedSend{}
	length, again := req.ContentLength, req.GetBody
	req.Body = &watchedBody{ReadCloser: req.Body, send: s, left: length}
	if again != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			body, err := again()
			if err != nil {
				return nil, err
			}
			return &watchedBody{ReadCloser: body, send: s, left: length}, nil
		}
	}
	return s
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.send.mu.Lock()
	defer b.send.mu.Unlock()
	if b.send.stopped {
		return 0, errSendStopped
	}
	if b.left -= int64(n); b.left <= 0 {
		b.send.finished = true
	}
	return n, err
}

// stop reports whether the body was sent only in part, and sees to it that it stays so: the
// transport may still be writing when it reports an error.
func (s *watchedSend) stop() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return !s.finished
}
