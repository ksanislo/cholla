package main

import (
	"encoding/json"
	"maps"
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
	// Installed makes it a version that switches models by name. The first of --models is
	// loaded at first and should be in here.
	Installed map[string]mockInstalled `json:"installed"`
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
	// IdleS is left out when it is not set.
	IdleS *float64 `json:"idle_s"`
	// Target is the model that is coming, while the state is loading or switching.
	Target         string `json:"target"`
	AdvisedSlots   int    `json:"advised_slots"`
	AdvisedContext int    `json:"advised_context"`
	ContextTotal   int    `json:"context_total"`
	ContextActive  int    `json:"context_active"`
	Capacity       bool   `json:"capacity"`
	NoImages       bool   `json:"no_images"`
}

// mockInstalled is a model that the mock can load.
type mockInstalled struct {
	Slots    int  `json:"slots"`
	Context  int  `json:"context"`
	LoadMS   int  `json:"load_ms"`
	NoImages bool `json:"no_images"`
	// Fails makes its load end in the state "failed".
	Fails bool `json:"fails"`
}

func (c *mockCapacity) write(w http.ResponseWriter, state, model string, slots, busy, size int) {
	if !c.Capacity {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	slotCounts := map[string]any{"total": slots, "busy": busy}
	memory := map[string]any{"per_chat": size}
	body := map[string]any{"format": 1, "state": state, "model": model, "images": !c.NoImages, "queued": 0, "version": "mock", "slots": slotCounts, "context": memory}
	if c.IdleS != nil {
		body["idle_s"] = *c.IdleS
	}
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
	port    *mockPort // nil in unit tests
	model   string    // the loaded one
	state   saguaroState
	active  int
	loads   int
	swaps   int
	seen    int
	mu      sync.Mutex
}

func newSaguaro(model string, slots int) *saguaro {
	return &saguaro{model: model, state: saguaroState{Status: saguaroStatusOK, Slots: slots, Context: 131072}}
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

	var req inferenceRequest
	_ = json.Unmarshal(body, &req)

	s.mu.Lock()
	s.lastReq = rec
	s.seen++
	if s.startSwap(req.Model) {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "30")
		writeSaguaroError(w, map[string]any{"message": "loading model " + req.Model, "type": "server_error", "code": "model_loading"})
		return
	}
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

// startSwap begins to load an installed model that is not the loaded one. The caller holds
// the lock.
func (s *saguaro) startSwap(model string) bool {
	next, ok := s.state.Installed[model]
	if !ok || model == s.model || s.state.Status != saguaroStatusOK {
		return false
	}
	s.state.Status, s.state.Target = "switching", model
	s.swaps++
	go s.swap(model, next)
	return true
}

// swap lets running answers finish, closes the port for a moment and then loads.
func (s *saguaro) swap(model string, next mockInstalled) {
	for s.running() > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // for the 503 to get out
	load := time.Duration(next.LoadMS) * time.Millisecond
	if s.port != nil {
		s.port.close()
		time.Sleep(load / 2)
		s.port.open()
	}
	s.set(func() { s.state.Status = "loading" })
	time.Sleep(load / 2)
	s.set(func() {
		if next.Fails {
			s.state.Status = "failed"
			return
		}
		s.state.Status, s.state.Target, s.state.Unloaded, s.model = saguaroStatusOK, "", false, model
	})
}

func (s *saguaro) running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *saguaro) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

// current returns the state with the numbers of the loaded model, and its name.
func (s *saguaro) current() (state saguaroState, model string, busy int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state = s.state
	if own, ok := state.Installed[s.model]; ok {
		state.Slots, state.Context, state.AdvisedContext, state.NoImages = own.Slots, own.Context, own.Context, own.NoImages
	}
	return state, s.model, s.active + state.Busy
}

func writeSaguaroError(w http.ResponseWriter, detail map[string]any) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": detail})
}

func (srv *mockServer) handleSaguaroHealth(w http.ResponseWriter, _ *http.Request) {
	state, model, _ := srv.saguaro.current()
	code := http.StatusOK
	if state.Status == "loading" || state.Status == "failed" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": state.Status, "model": model, "unloaded": state.Unloaded, "model_quant": "mock-q4"})
}

// handleSaguaroModels lists the aliases as models that name the one they stand for.
// With Installed it lists the loaded model, or on request everything it could load.
func (srv *mockServer) handleSaguaroModels(w http.ResponseWriter, r *http.Request) {
	if state, model, _ := srv.saguaro.current(); len(state.Installed) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"object": objectList, "data": installedList(&state, model, r.URL.Query().Get("installed") == "1")})
		return
	}
	data := make([]map[string]any, 0, len(srv.cfg.models))
	for i, name := range srv.cfg.models {
		entry := map[string]any{"id": name, "object": objectModel, "owned_by": "saguaro"}
		if i > 0 {
			entry["alias_of"] = srv.cfg.models[0]
		}
		data = append(data, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": objectList, "data": data})
}

func installedList(state *saguaroState, loaded string, all bool) []map[string]any {
	data := make([]map[string]any, 0, len(state.Installed))
	for name, model := range state.Installed {
		entry := map[string]any{"id": name, "object": objectModel, "owned_by": "saguaro"}
		if all {
			entry["loaded"], entry["context_length"], entry["context_advised"] = name == loaded && !state.Unloaded, model.Context, model.Context
			entry["slots"], entry["images"], entry["quant"], entry["load_s"] = model.Slots, !model.NoImages, "mock-q4", float64(model.LoadMS)/1000
			entry["params"], entry["size_bytes"] = 35_000_000_000, 21_000_000_000
		} else if name != loaded {
			continue
		}
		data = append(data, entry)
	}
	slices.SortFunc(data, func(x, y map[string]any) int {
		if x["id"] == loaded {
			return -1
		}
		if y["id"] == loaded {
			return 1
		}
		return strings.Compare(x["id"].(string), y["id"].(string)) //nolint:forcetypeassert,errcheck // set above
	})
	return data
}

func (srv *mockServer) handleSaguaroSlots(w http.ResponseWriter, _ *http.Request) {
	state, _, busy := srv.saguaro.current()
	slots := []map[string]any{}
	if !state.Unloaded {
		slots = slotList(state.Slots, busy, state.Context)
	}
	writeJSON(w, http.StatusOK, slots)
}

func (srv *mockServer) handleSaguaroCapacity(w http.ResponseWriter, _ *http.Request) {
	state, model, busy := srv.saguaro.current()
	status := state.Status
	switch {
	case status == saguaroStatusOK && state.Unloaded:
		status = "unloaded"
	case status == saguaroStatusOK:
		status = "ready"
	}
	state.write(w, status, model, state.Slots, busy, state.Context)
}

func (srv *mockServer) handleSaguaroPS(w http.ResponseWriter, _ *http.Request) {
	state, model, _ := srv.saguaro.current()
	models := []map[string]any{}
	if !state.Unloaded {
		expires := "0001-01-01T00:00:00Z"
		if state.ExpiresIn > 0 {
			expires = time.Now().Add(time.Duration(state.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
		}
		models = append(models, map[string]any{"name": model, "expires_at": expires})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

// handleSetSaguaro changes the fields that the body names and leaves the others.
func (srv *mockServer) handleSetSaguaro(w http.ResponseWriter, r *http.Request) {
	srv.saguaro.mu.Lock()
	defer srv.saguaro.mu.Unlock()
	next := srv.saguaro.state
	next.Installed = maps.Clone(next.Installed) // the old one may still be read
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
	return map[string]any{"active": s.active, "loads": s.loads, "requests": s.seen, "swaps": s.swaps, "model": s.model}
}
