package core

import (
	"net/http"

	"github.com/tidwall/gjson"
)

// DiscardedAnswer takes the answer to a request without a client.
type DiscardedAnswer struct {
	header http.Header
	body   []byte // the beginning
	status int
}

// NewDiscardedAnswer returns one for a single request.
func NewDiscardedAnswer() *DiscardedAnswer { return &DiscardedAnswer{header: http.Header{}} }

// Failed also knows the errors that a Saguaro sends after a 200, when the request had to wait.
func (d *DiscardedAnswer) Failed() bool {
	said := gjson.GetBytes(d.body, "error")
	return d.status >= http.StatusBadRequest || said.IsObject() || said.Type == gjson.String
}

// Status is 0 if the answer had none.
func (d *DiscardedAnswer) Status() int { return d.status }

func (d *DiscardedAnswer) Header() http.Header { return d.header }

func (d *DiscardedAnswer) WriteHeader(status int) { d.status = status }

func (d *DiscardedAnswer) Write(p []byte) (int, error) {
	d.body = append(d.body, p[:min(len(p), maxRefusalBody-len(d.body))]...)
	return len(p), nil
}
