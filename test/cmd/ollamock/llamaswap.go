package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// modelServerPath is where the resident model's own server is found, under the model's name.
const modelServerPath = "/_model"

const (
	swapStateStarting = "starting"
	swapStateReady    = "ready"

	// llamaSwapDrainTimeout mirrors the grace period llama-swap gives active
	// requests after SIGTERM.
	llamaSwapDrainTimeout = 30 * time.Second
	defaultDrainTimeout   = 10 * time.Second
)

// llamaSwap models the parts of llama-swap that matter to a router in front of
// it: one resident model at a time, requests for another model queue until the
// resident one is idle, and loading takes time.
type llamaSwap struct {
	began time.Time
	// changed is closed and replaced on every state change, waking all waiters.
	changed chan struct{}
	lastReq *recordedRequest
	loaded  string
	state   string
	// slots is what a test can change on /_mock/swap.
	slots     swapSlots
	loadDelay time.Duration
	inFlight  int
	peak      int
	waiting   int
	loads     int
	swaps     int
	mu        sync.Mutex
}

// swapSlots describes the slots of the resident model, as its own server reports them.
type swapSlots struct {
	// Models overrides slots and context for some models.
	Models map[string]modelSlots `json:"models"`
	mockCapacity
	// Busy is how many are taken by requests that went to the model's server directly.
	Busy  int `json:"busy"`
	Slots int `json:"slots"`
	// CountPrompt makes the answer's usage say a token for every four bytes of the request,
	// as /count_tokens does, instead of a fixed number.
	CountPrompt bool `json:"count_prompt"`
	Context     int  `json:"context"`
}

type modelSlots struct {
	Slots   int `json:"slots"`
	Context int `json:"context"`
}

// recordedRequest is the last inference request as the backend saw it, so a
// test can assert what a proxy forwarded.
type recordedRequest struct {
	Headers http.Header     `json:"headers"`
	Path    string          `json:"path"`
	Body    json.RawMessage `json:"body,omitempty"`
}

func newLlamaSwap(loadDelay time.Duration, preloaded string) *llamaSwap {
	s := &llamaSwap{began: time.Now(), changed: make(chan struct{}), loadDelay: loadDelay, slots: swapSlots{Slots: 4, Context: 131072}}
	if preloaded != "" {
		s.loaded, s.state = preloaded, swapStateReady
	}
	return s
}

// broadcast wakes every waiter. Caller holds mu.
func (s *llamaSwap) broadcast() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// acquire blocks until model is resident and ready, starting a load when the
// current model is idle. It returns the context error if the caller gives up.
func (s *llamaSwap) acquire(ctx context.Context, model string) error {
	s.mu.Lock()
	for {
		if s.loaded == model && s.state == swapStateReady {
			s.inFlight++
			s.peak = max(s.peak, s.inFlight)
			s.mu.Unlock()
			return nil
		}
		if s.loaded != model && s.state != swapStateStarting && s.inFlight == 0 {
			s.startLoad(model)
		}
		changed := s.changed
		s.waiting++
		s.mu.Unlock()

		var err error
		select {
		case <-changed:
		case <-ctx.Done():
			err = ctx.Err()
		}

		s.mu.Lock()
		s.waiting--
		if err != nil {
			s.mu.Unlock()
			return err
		}
	}
}

// startLoad begins loading model. The load is detached from the request that
// triggered it, as in llama-swap: a client leaving does not abort it. Caller
// holds mu.
func (s *llamaSwap) startLoad(model string) {
	if s.loaded != "" {
		s.swaps++
	}
	s.loads++
	s.loaded, s.state = model, swapStateStarting
	time.AfterFunc(s.loadDelay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.state = swapStateReady
		s.broadcast()
	})
}

func (s *llamaSwap) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight--
	if s.inFlight == 0 {
		s.broadcast()
	}
}

func (s *llamaSwap) record(r *http.Request, body []byte) {
	rec := &recordedRequest{Headers: r.Header.Clone(), Path: r.URL.Path}
	if json.Valid(body) {
		rec.Body = body
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReq = rec
}

func (s *llamaSwap) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"loaded":         s.loaded,
		"in_flight":      s.inFlight,
		"peak_in_flight": s.peak,
		"waiting":        s.waiting,
		"loads":          s.loads,
		"swaps":          s.swaps,
	}
}

// resetCounters clears the counters but leaves the resident model alone, since
// a stats reset does not unload anything.
func (s *llamaSwap) resetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peak, s.loads, s.swaps, s.lastReq = s.inFlight, 0, 0, nil
}

// inference gates an inference handler on the requested model being resident.
// Without --llama-swap it returns the handler untouched.
func (srv *mockServer) inference(inner http.HandlerFunc) http.HandlerFunc {
	if srv.saguaro != nil {
		return func(w http.ResponseWriter, r *http.Request) {
			body := readBody(r)
			r.Body = io.NopCloser(bytes.NewReader(body))
			srv.saguaroInference(w, r, body, inner)
		}
	}
	if srv.swap == nil {
		return inner
	}
	return func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		r.Body = io.NopCloser(bytes.NewReader(body))

		var req inferenceRequest
		_ = json.Unmarshal(body, &req)
		model := req.Model
		if model == "" && len(srv.cfg.models) > 0 {
			model = srv.cfg.models[0]
		}
		if !srv.hasOllamaModel(model) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no router for requested model"})
			return
		}

		srv.swap.record(r, body)
		if err := srv.swap.acquire(r.Context(), model); err != nil {
			return
		}
		defer srv.swap.release()
		inner(w, r)
	}
}

// handleModelSlots answers for the model's own server, which is this one under another path. That
// of a model that has gone answers nobody: llama-swap starts each on a port of its own.
func (srv *mockServer) handleModelSlots(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		writeJSON(w, http.StatusTeapot, map[string]string{"error": "the proxy's key was sent to the model"})
		return
	}
	srv.swap.mu.Lock()
	state, busy, model := srv.swap.slots, srv.swap.inFlight+srv.swap.slots.Busy, srv.swap.loaded
	srv.swap.mu.Unlock()
	if asked := r.PathValue("model"); asked != "" && asked != model {
		panic(http.ErrAbortHandler) // closes the connection without an answer
	}
	if own, ok := state.Models[model]; ok {
		state.Slots, state.Context = own.Slots, own.Context
		state.AdvisedContext = own.Context
	}
	if strings.HasSuffix(r.URL.Path, "/capacity") {
		state.write(w, &mockLoad{
			state: "ready", model: model, started: srv.swap.began, slots: state.Slots, size: state.Context,
			busy: min(busy, state.Slots), queued: max(0, busy-state.Slots),
		})
		return
	}
	writeJSON(w, http.StatusOK, slotList(state.Slots, busy, state.Context))
}

func slotList(count, busy, size int) []map[string]any {
	slots := make([]map[string]any, 0, count)
	for i := range count {
		slots = append(slots, map[string]any{"id": i, "n_ctx": size, "is_processing": i < busy})
	}
	return slots
}

func (srv *mockServer) handleSetSwap(w http.ResponseWriter, r *http.Request) {
	srv.swap.mu.Lock()
	defer srv.swap.mu.Unlock()
	next := srv.swap.slots
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	srv.swap.slots = next
	writeJSON(w, http.StatusOK, next)
}

func (srv *mockServer) handleRunning(w http.ResponseWriter, r *http.Request) {
	srv.swap.mu.Lock()
	running := []map[string]any{}
	if srv.swap.loaded != "" {
		running = append(running, map[string]any{
			"model":       srv.swap.loaded,
			"state":       srv.swap.state,
			"cmd":         "",
			"proxy":       "http://" + r.Host + modelServerPath + "/" + url.PathEscape(srv.swap.loaded),
			"ttl":         0,
			"name":        "",
			"description": "",
		})
	}
	srv.swap.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"running": running})
}

func (srv *mockServer) handleLastRequest(w http.ResponseWriter, _ *http.Request) {
	srv.swap.mu.Lock()
	last := srv.swap.lastReq
	srv.swap.mu.Unlock()
	if last == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no inference request recorded"})
		return
	}
	writeJSON(w, http.StatusOK, last)
}
