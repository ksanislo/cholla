package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Ways a Saguaro turns a request away, set as "refuse" on /_mock/saguaro.
const (
	saguaroRefuseBusy    = "busy"         // 503 with Retry-After: another host may take it
	saguaroRefuseExpired = "wait_expired" // 503 without: the client's own time limit ran out
)

const saguaroStatusOK = "ok"

// saguaroState is what a test can change on /_mock/saguaro.
type saguaroState struct {
	// Status is what /health reports. Anything but "ok" also turns requests away.
	Status string `json:"status"`
	// Refuse is one of the constants above, or empty.
	Refuse string `json:"refuse"`
	mockCapacity
	// ExpiresIn is the seconds until the idle unload that /api/ps reports, 0 for never.
	ExpiresIn int `json:"expires_in"`
	// Busy is how many slots are taken by requests this mock did not receive.
	Busy     int  `json:"busy"`
	Slots    int  `json:"slots"`
	Context  int  `json:"context"`
	Unloaded bool `json:"unloaded"`
}

// mockCapacity is what GET /capacity says beyond the slots. Without Capacity there is no such
// path, as in older versions. A number that is 0 is left out, which means unknown.
type mockCapacity struct {
	// Target is the model that is coming, while the state is loading or switching.
	Target         string `json:"target"`
	AdvisedSlots   int    `json:"advised_slots"`
	AdvisedContext int    `json:"advised_context"`
	ContextTotal   int    `json:"context_total"`
	ContextActive  int    `json:"context_active"`
	Capacity       bool   `json:"capacity"`
}

func (c *mockCapacity) write(w http.ResponseWriter, state, model string, slots, busy, size int) {
	if !c.Capacity {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	slotCounts := map[string]any{"total": slots, "busy": busy}
	memory := map[string]any{"per_chat": size}
	body := map[string]any{"format": 1, "state": state, "model": model, "images": true, "queued": 0, "version": "mock", "slots": slotCounts, "context": memory}
	if c.Target != "" {
		body["target"] = c.Target
	}
	if c.AdvisedSlots > 0 {
		slotCounts["advised"] = c.AdvisedSlots
	}
	if c.AdvisedContext > 0 {
		memory["advised"] = c.AdvisedContext
	}
	if c.ContextTotal > 0 {
		memory["total"], memory["active"], memory["kept"] = c.ContextTotal, c.ContextActive, 0
	}
	writeJSON(w, http.StatusOK, body)
}

// saguaro models the parts of Saguaro that matter to a router: one model under several
// names, a state on /health, slots, and an idle unload that the next request undoes.
type saguaro struct {
	lastReq *recordedRequest
	state   saguaroState
	active  int
	loads   int
	seen    int
	mu      sync.Mutex
}

func newSaguaro(slots int) *saguaro {
	return &saguaro{state: saguaroState{Status: saguaroStatusOK, Slots: slots, Context: 131072}}
}

func (srv *mockServer) saguaroHandlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /slots", srv.wrap(srv.handleSaguaroSlots))
	mux.HandleFunc("GET /capacity", srv.wrap(srv.handleSaguaroCapacity))
	mux.HandleFunc("POST /_mock/saguaro", srv.handleSetSaguaro)
	mux.HandleFunc("GET /_mock/last-request", srv.handleSaguaroLastRequest)
}

// saguaroInference answers any model name with the one model, as Saguaro does.
func (srv *mockServer) saguaroInference(w http.ResponseWriter, r *http.Request, body []byte, inner http.HandlerFunc) {
	s := srv.saguaro
	rec := &recordedRequest{Headers: r.Header.Clone(), Path: r.URL.Path}
	if json.Valid(body) {
		rec.Body = body
	}

	s.mu.Lock()
	s.lastReq = rec
	s.seen++
	status, refuse := s.state.Status, s.state.Refuse
	if status == saguaroStatusOK && refuse == "" {
		if s.state.Unloaded {
			s.loads++
			s.state.Unloaded = false
		}
		s.active++
	}
	s.mu.Unlock()

	switch {
	case refuse == saguaroRefuseExpired:
		writeSaguaroError(w, map[string]any{"message": "the request waited too long", "type": "server_error", "code": "wait_expired", "saguaro_code": "ERR-10"})
		return
	case status != saguaroStatusOK || refuse == saguaroRefuseBusy:
		w.Header().Set("Retry-After", "1")
		writeSaguaroError(w, map[string]any{"message": "the model is loading", "type": "server_error", "code": "model_loading"})
		return
	}
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()
	inner(w, r)
}

func writeSaguaroError(w http.ResponseWriter, detail map[string]any) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": detail})
}

func (srv *mockServer) handleSaguaroHealth(w http.ResponseWriter, _ *http.Request) {
	srv.saguaro.mu.Lock()
	state := srv.saguaro.state
	srv.saguaro.mu.Unlock()
	code := http.StatusOK
	if state.Status == "loading" || state.Status == "failed" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": state.Status, "model": srv.cfg.models[0], "unloaded": state.Unloaded})
}

// handleSaguaroModels lists the aliases as models that name the one they stand for.
func (srv *mockServer) handleSaguaroModels(w http.ResponseWriter, _ *http.Request) {
	data := make([]map[string]any, 0, len(srv.cfg.models))
	for i, name := range srv.cfg.models {
		entry := map[string]any{"id": name, "object": "model", "owned_by": "saguaro"}
		if i > 0 {
			entry["alias_of"] = srv.cfg.models[0]
		}
		data = append(data, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": objectList, "data": data})
}

func (srv *mockServer) handleSaguaroSlots(w http.ResponseWriter, _ *http.Request) {
	srv.saguaro.mu.Lock()
	state, busy := srv.saguaro.state, srv.saguaro.active+srv.saguaro.state.Busy
	srv.saguaro.mu.Unlock()
	slots := []map[string]any{}
	if !state.Unloaded {
		slots = slotList(state.Slots, busy, state.Context)
	}
	writeJSON(w, http.StatusOK, slots)
}

func (srv *mockServer) handleSaguaroCapacity(w http.ResponseWriter, _ *http.Request) {
	srv.saguaro.mu.Lock()
	state, busy := srv.saguaro.state, srv.saguaro.active+srv.saguaro.state.Busy
	srv.saguaro.mu.Unlock()
	status := state.Status
	switch {
	case status == saguaroStatusOK && state.Unloaded:
		status = "unloaded"
	case status == saguaroStatusOK:
		status = "ready"
	}
	state.write(w, status, srv.cfg.models[0], state.Slots, busy, state.Context)
}

func (srv *mockServer) handleSaguaroPS(w http.ResponseWriter, _ *http.Request) {
	srv.saguaro.mu.Lock()
	state := srv.saguaro.state
	srv.saguaro.mu.Unlock()
	models := []map[string]any{}
	if !state.Unloaded {
		expires := "0001-01-01T00:00:00Z"
		if state.ExpiresIn > 0 {
			expires = time.Now().Add(time.Duration(state.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
		}
		models = append(models, map[string]any{"name": srv.cfg.models[0], "expires_at": expires})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

// handleSetSaguaro changes the fields that the body names and leaves the others.
func (srv *mockServer) handleSetSaguaro(w http.ResponseWriter, r *http.Request) {
	srv.saguaro.mu.Lock()
	defer srv.saguaro.mu.Unlock()
	next := srv.saguaro.state
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !slices.Contains([]string{"", saguaroRefuseBusy, saguaroRefuseExpired}, next.Refuse) || strings.TrimSpace(next.Status) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown status or refuse"})
		return
	}
	srv.saguaro.state = next
	writeJSON(w, http.StatusOK, next)
}

func (srv *mockServer) handleSaguaroLastRequest(w http.ResponseWriter, _ *http.Request) {
	srv.saguaro.mu.Lock()
	last := srv.saguaro.lastReq
	srv.saguaro.mu.Unlock()
	if last == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no inference request recorded"})
		return
	}
	writeJSON(w, http.StatusOK, last)
}

func (s *saguaro) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"active": s.active, "loads": s.loads, "requests": s.seen}
}
