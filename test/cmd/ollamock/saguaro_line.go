package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultTurnRank = 5
	waitingBeat     = 2 * time.Second
)

var errWaitExpired = errors.New("the request's own time limit ran out")

// mockTurn is a request at a Saguaro that takes more of them than it has places.
type mockTurn struct {
	began, first, ranSince time.Time // first is when it got a place, ranSince when it last did
	pausedAt               time.Time
	paused                 time.Duration
	number, rank           int
	runs                   bool
}

func (t *mockTurn) begun() bool { return !t.first.IsZero() }

// waitingLine decides which requests have a place. The caller of its methods holds the lock
// of the Saguaro, apart from wait.
type waitingLine struct {
	turns   map[int]*mockTurn
	changed chan struct{} // closed at every change
}

func newWaitingLine() waitingLine {
	return waitingLine{turns: map[int]*mockTurn{}, changed: make(chan struct{})}
}

// rankOf reads what a Saguaro 1.4.5 is told in headers, where a rank wins over a priority.
func rankOf(header http.Header) int {
	for _, name := range []string{"X-Saguaro-Rank", "X-Saguaro-Priority"} {
		value := strings.ToLower(header.Get(name))
		if rank, ok := map[string]int{"low": 0, "normal": defaultTurnRank, "high": 9}[value]; ok {
			return rank
		}
		if rank, err := strconv.Atoi(value); err == nil && rank >= 0 && rank <= 9 {
			return rank
		}
	}
	return defaultTurnRank
}

// arrange gives the places to the highest ranks. A running request keeps its place among
// equals, and of those that have to make way the last one to get a place goes first.
func (l *waitingLine) arrange(places int) {
	order := make([]*mockTurn, 0, len(l.turns))
	for _, turn := range l.turns {
		order = append(order, turn)
	}
	slices.SortFunc(order, func(x, y *mockTurn) int {
		switch {
		case x.rank != y.rank:
			return y.rank - x.rank
		case x.runs != y.runs:
			if x.runs {
				return -1
			}
			return 1
		case x.runs:
			return x.ranSince.Compare(y.ranSince)
		}
		return cmp.Compare(x.number, y.number)
	})
	now := time.Now()
	for i, turn := range order {
		runs := i < places
		if runs == turn.runs {
			continue
		}
		turn.runs = runs
		switch {
		case !runs:
			turn.pausedAt = now
			continue
		case turn.begun():
			turn.paused += now.Sub(turn.pausedAt)
		default:
			turn.first = now
		}
		turn.ranSince = now
	}
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *waitingLine) counts() (running, queued, paused int) {
	for _, turn := range l.turns {
		switch {
		case turn.runs:
			running++
		case turn.begun():
			paused++
		default:
			queued++
		}
	}
	return running, queued, paused
}

// turnWriter lets a request write only while it has a place, and tells a stream meanwhile
// that it is waiting.
type turnWriter struct {
	http.ResponseWriter
	expired <-chan time.Time // the time limit of the request for its wait
	ctx     context.Context  //nolint:containedctx // it belongs to the one request that this writes for
	s       *saguaro
	turn    *mockTurn
	stream  bool
	began   bool // the header is out
	mu      sync.Mutex
}

func (w *turnWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *turnWriter) WriteHeader(status int) {
	if !w.began {
		w.began = true
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *turnWriter) Write(data []byte) (int, error) {
	if err := w.wait(); err != nil {
		return 0, err
	}
	w.WriteHeader(http.StatusOK)
	return w.ResponseWriter.Write(data)
}

// admitted waits for the first place, for maxWait seconds at most, and answers the request
// itself if there is none in that time.
func (w *turnWriter) admitted(maxWait string) bool {
	if limit, err := strconv.ParseFloat(maxWait, 64); err == nil && limit > 0 {
		expires := time.NewTimer(time.Duration(limit * float64(time.Second)))
		defer expires.Stop()
		w.expired = expires.C
	}
	err := w.wait()
	if errors.Is(err, errWaitExpired) {
		w.refuse(expiredWait())
	}
	return err == nil
}

// wait returns when the request has a place, or with an error when its client has left.
func (w *turnWriter) wait() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	told := false
	beat := time.NewTicker(waitingBeat)
	defer beat.Stop()
	for {
		w.s.mu.Lock()
		runs, begun, changed := w.turn.runs, w.turn.begun(), w.s.line.changed
		w.s.mu.Unlock()
		if runs {
			if told {
				w.comment("running")
			}
			return nil
		}
		expired := w.expired
		if begun {
			expired = nil // it is about the wait for a first turn
		}
		select {
		case <-changed:
		case <-expired:
			return errWaitExpired
		case <-w.ctx.Done():
			return w.ctx.Err()
		case <-beat.C:
			if w.stream {
				told = true
				w.comment("waiting started=" + strconv.FormatBool(begun) + "; in line")
			}
		}
	}
}

// refuse ends a request that had no turn: with a 503, or in a stream that has begun with an event.
func (w *turnWriter) refuse(detail map[string]any) {
	detail["started"] = false
	if !w.began {
		writeSaguaroError(w.ResponseWriter, detail)
		return
	}
	event, err := json.Marshal(map[string]any{"error": detail})
	if err == nil {
		_, _ = w.ResponseWriter.Write(append(append([]byte("data: "), event...), "\n\n"...))
	}
}

func (w *turnWriter) comment(text string) {
	if !w.began {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.WriteString(w.ResponseWriter, ": saguaro "+text+"\n\n")
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
