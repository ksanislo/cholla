package core

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/ports"
)

// FirstData notes when the first part of a stream arrives that is more than a comment. A
// host sends comments to keep the connection open while a request still waits there.
type FirstData struct {
	io.ReadCloser
	started time.Time
	afterMs atomic.Int64 // 0 until then; the engines may read on another goroutine
}

// WatchFirstData puts a FirstData in front of the body of resp, or returns nil when that is
// no event stream.
func WatchFirstData(resp *http.Response, started time.Time) *FirstData {
	if !strings.HasPrefix(resp.Header.Get(constants.HeaderContentType), "text/event-stream") {
		return nil
	}
	watched := &FirstData{ReadCloser: resp.Body, started: started}
	resp.Body = watched
	return watched
}

func (f *FirstData) Read(p []byte) (int, error) {
	n, err := f.ReadCloser.Read(p)
	if f.afterMs.Load() == 0 && !onlyComments(p[:n]) {
		f.afterMs.Store(max(1, time.Since(f.started).Milliseconds()))
	}
	return n, err
}

// Note corrects the time that stats has, if there was any data.
func (f *FirstData) Note(stats *ports.RequestStats) {
	if f == nil {
		return
	}
	if after := f.afterMs.Load(); after > 0 {
		stats.FirstDataMs = after
	}
}

func onlyComments(part []byte) bool {
	for len(part) > 0 {
		line, rest, _ := bytes.Cut(part, []byte("\n"))
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] != ':' {
			return false
		}
		part = rest
	}
	return true
}
