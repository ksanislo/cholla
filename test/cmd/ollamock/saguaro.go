package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Ways a Saguaro turns a request away, set as "refuse" on /_mock/saguaro.
const (
	saguaroRefuseBusy    = "busy"         // 503 with Retry-After: another host may take it
	saguaroRefuseStart   = "starting"     // 503 without: what 1.4.4 says while its engine starts
	saguaroRefuseExpired = "wait_expired" // 503 without: the client's own time limit ran out
	saguaroRefuseSwitch  = "switch"       // 409, only for an installed model that is not loaded
	saguaroRefuseSwitch4 = "switch_1.4.4" // the same as 1.4.4 says it, without a code
)

const saguaroStatusOK = "ok"

// saguaroState is what a test can change on /_mock/saguaro.
type saguaroState struct {
	// Installed makes it a version that switches models by name. The first of --models is
	// loaded at first and should be in here.
	Installed map[string]mockInstalled `json:"installed"`
	// Fail is an answer that replaces those to inference requests, or nil.
	Fail *mockFailure `json:"fail"`
	// Status is what /health reports. Anything but "ok" also turns requests away.
	Status string `json:"status"`
	// Refuse is one of the constants above, or empty.
	Refuse string `json:"refuse"`
	// RequestState makes it a version with GET /requests, which gives this state to all that
	// run, such as "writing" or "paused".
	RequestState string `json:"request_state"`
	mockCapacity
	// ExpiresIn is the seconds until the idle unload that /api/ps reports, 0 for never.
	ExpiresIn int `json:"expires_in"`
	// Busy is how many slots are taken by requests this mock did not receive.
	Busy     int  `json:"busy"`
	Slots    int  `json:"slots"`
	Context  int  `json:"context"`
	Unloaded bool `json:"unloaded"`
	// StrictContext refuses requests that do not fit, with a token for every four bytes.
	StrictContext bool `json:"strict_context"`
	// CountTokens makes it a version that counts tokens.
	CountTokens bool `json:"count_tokens"`
	// Waiting sends comments before the answer to a stream, as for a request in line.
	Waiting bool `json:"waiting"`
	// KeepsChats makes it a version that lists the chats it keeps.
	KeepsChats bool `json:"keeps_chats"`
}

// mockChat is an entry of GET /chats.
type mockChat struct {
	Tag    string `json:"tag"`
	Model  string `json:"model"`
	Where  string `json:"where"`
	At     int64  `json:"at"`
	Tokens int    `json:"tokens"`
}

// mockFailure is an error answer. Error is what goes under that name in its body.
type mockFailure struct {
	Error  map[string]any `json:"error"`
	Status int            `json:"status"`
}

// UnmarshalJSON starts afresh, or an answer would keep the fields of the one set before.
func (f *mockFailure) UnmarshalJSON(data []byte) error {
	type plain mockFailure
	var next plain
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	*f = mockFailure(next)
	return nil
}

// mockCapacity is what GET /capacity says beyond the slots. Without Capacity there is no such
// path, as in older versions. A number that is 0 is left out, which means unknown.
type mockCapacity struct {
	// Extra is added to the answer as it is, for all that a router only passes on or reads.
	Extra map[string]any `json:"extra"`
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
	// Extra is added to the model's entry, and while it is loaded to /capacity as well.
	Extra map[string]any `json:"extra"`
	// Aliases are listed in the entry, and requests may use them.
	Aliases  []string `json:"aliases"`
	Slots    int      `json:"slots"`
	Context  int      `json:"context"`
	LoadMS   int      `json:"load_ms"`
	NoImages bool     `json:"no_images"`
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
	if _, pauses := c.Extra["priority_range"]; pauses {
		// More requests than slots are taken, and those left over wait.
		slotCounts["busy"], body["paused"] = min(busy, slots), max(0, busy-slots)
	}
	for name, value := range c.Extra {
		if value == nil && name != "unloads_in_s" {
			delete(body, name)
			continue
		}
		body[name] = value
	}
	writeJSON(w, http.StatusOK, body)
}

// saguaro models the parts of Saguaro that matter to a router: one model under several
// names, a state on /health, slots, and an idle unload that the next request undoes.
type saguaro struct {
	lastReq *recordedRequest
	port    *mockPort // nil in unit tests
	chats   map[string]mockChat
	// running and ended are the rows of GET /requests, by the number of the request.
	runningRows map[int]map[string]any
	endedRows   []map[string]any
	model       string // the loaded one
	state       saguaroState
	rev         int // of chats
	rowRev      int // of endedRows
	active      int
	loads       int
	swaps       int
	seen        int
	mu          sync.Mutex
}

func (s *saguaroState) refusesSwitch() bool {
	return s.Refuse == saguaroRefuseSwitch || s.Refuse == saguaroRefuseSwitch4
}

func newSaguaro(model string, slots int) *saguaro {
	return &saguaro{model: model, chats: map[string]mockChat{}, runningRows: map[int]map[string]any{}, state: saguaroState{Status: saguaroStatusOK, Slots: slots, Context: 131072}}
}

func (srv *mockServer) saguaroHandlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /slots", srv.wrap(srv.handleSaguaroSlots))
	mux.HandleFunc("GET /capacity", srv.wrap(srv.handleSaguaroCapacity))
	mux.HandleFunc("POST /v1/messages/count_tokens", srv.wrap(srv.handleSaguaroCount))
	mux.HandleFunc("GET /requests", srv.wrap(srv.handleSaguaroRequests))
	mux.HandleFunc("GET /chats", srv.wrap(srv.handleSaguaroChats))
	mux.HandleFunc("POST /_mock/chats", srv.handleSetSaguaroChats)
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
	req.Model = s.realName(req.Model)
	if status, detail := s.failure(&req, len(body)); detail != nil {
		s.mu.Unlock()
		writeJSON(w, status, map[string]any{"error": detail})
		return
	}
	if _, installed := s.state.Installed[req.Model]; installed && req.Model != s.model && s.state.refusesSwitch() {
		detail := map[string]any{
			"message": req.Model + " is installed, but this server does not switch models by request (load-by-name is off)", "type": "invalid_request_error", "saguaro_code": "ERR-6",
		}
		if s.state.Refuse == saguaroRefuseSwitch {
			detail["code"] = "model_switch_refused"
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": detail})
		return
	}
	if s.startSwap(req.Model) {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "30")
		writeSaguaroError(w, map[string]any{"message": "loading model " + req.Model + ": Saguaro starts again with it (a big model takes minutes)", "type": "server_error", "code": "model_loading", "saguaro_code": "ERR-7"})
		return
	}
	status, refuse, waiting := s.state.Status, s.state.Refuse, s.state.Waiting
	takes := refuse == "" || s.state.refusesSwitch()
	if status == saguaroStatusOK && takes {
		if s.state.Unloaded {
			s.loads++
			s.state.Unloaded = false
		}
		s.active++
	}
	number, began := s.seen, time.Now()
	if status == saguaroStatusOK && takes {
		s.runningRows[number] = map[string]any{
			"id": r.Header.Get("X-Saguaro-Request-Id"), "client": r.Header.Get("X-Saguaro-Client"), "model": s.model,
			"at": began.Unix(), "stream": resolveStream(req.Stream, false), "prompt_tokens": 1000, "reused": 400, "reused_from": "card", "output_tokens": 7, "tok_s": 12.5,
		}
	}
	s.mu.Unlock()

	switch {
	case refuse == saguaroRefuseExpired:
		writeSaguaroError(w, map[string]any{"message": "the inference queue wait deadline expired; retry later", "type": "server_error", "code": "wait_expired", "saguaro_code": "ERR-10"})
		return
	case refuse == saguaroRefuseStart:
		writeSaguaroError(w, map[string]any{"message": "the model is starting; try again in a moment", "type": "invalid_request_error", "saguaro_code": "ERR-2"})
		return
	case status != saguaroStatusOK || refuse == saguaroRefuseBusy:
		w.Header().Set("Retry-After", "1")
		writeSaguaroError(w, map[string]any{"message": "the model is loading", "type": "server_error", "code": "model_loading", "saguaro_code": "ERR-7"})
		return
	}
	defer func() {
		s.mu.Lock()
		s.active--
		s.endRow(number, time.Since(began).Seconds())
		s.keepChat(r.Header.Get("X-Saguaro-Chat-Tag"), len(body)/4)
		s.mu.Unlock()
	}()
	if waiting && resolveStream(req.Stream, false) {
		sendWaiting(w)
	}
	inner(w, r)
}

// endRow moves a request to those that have ended. Half its time went into reading, and the
// other half into writing. The caller holds the lock.
func (s *saguaro) endRow(number int, seconds float64) {
	row := s.runningRows[number]
	delete(s.runningRows, number)
	s.rowRev++
	row["rev"], row["state"], row["finish"], row["read_s"], row["write_s"], row["others_running"] = s.rowRev, "ended", "stop", seconds/2, seconds/2, 0
	s.endedRows = append(s.endedRows, row)
	s.endedRows = s.endedRows[max(0, len(s.endedRows)-500):]
}

func (srv *mockServer) handleSaguaroRequests(w http.ResponseWriter, r *http.Request) {
	s := srv.saguaro
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.RequestState == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	live, ended := []map[string]any{}, []map[string]any{}
	for _, row := range s.runningRows {
		row["state"] = s.state.RequestState
		live = append(live, row)
	}
	for _, row := range s.endedRows {
		if row["rev"].(int) > after { //nolint:forcetypeassert,errcheck // set above
			ended = append(ended, row)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rev": s.rowRev, "complete": true, "live": live, "ended": ended})
}

// keepChat records a conversation under each of its tags. The caller holds the lock.
func (s *saguaro) keepChat(tags string, tokens int) {
	for tag := range strings.SplitSeq(tags, ",") {
		if tag = strings.TrimSpace(tag); tag != "" {
			s.chats[tag] = mockChat{Tag: tag, Model: s.model, Where: "card", At: time.Now().Unix(), Tokens: tokens}
			s.rev++
		}
	}
}

func (srv *mockServer) handleSaguaroChats(w http.ResponseWriter, _ *http.Request) {
	s := srv.saguaro
	s.mu.Lock()
	chats, rev, able := slices.Collect(maps.Values(s.chats)), s.rev, s.state.KeepsChats
	s.mu.Unlock()
	if !able {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	slices.SortFunc(chats, func(x, y mockChat) int { return int(y.At - x.At) })
	writeJSON(w, http.StatusOK, map[string]any{"complete": true, "chats_rev": rev, "chats": chats})
}

// handleSetSaguaroChats replaces the kept chats by those in the body.
func (srv *mockServer) handleSetSaguaroChats(w http.ResponseWriter, r *http.Request) {
	var chats []mockChat
	if err := json.NewDecoder(r.Body).Decode(&chats); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	srv.saguaro.set(func() {
		clear(srv.saguaro.chats)
		for _, chat := range chats {
			srv.saguaro.chats[chat.Tag] = chat
		}
		srv.saguaro.rev++
	})
	writeJSON(w, http.StatusOK, chats)
}

// sendWaiting begins a stream as Saguaro does for a request that has to wait.
func sendWaiting(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, comment := range []string{"waiting started=false; 1 ahead", "waiting started=true", "running"} {
		_, _ = io.WriteString(w, ": saguaro "+comment+"\n\n")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(100 * time.Millisecond)
	}
}

// realName resolves an alias. The caller holds the lock.
func (s *saguaro) realName(name string) string {
	for model, about := range s.state.Installed {
		if slices.Contains(about.Aliases, name) {
			return model
		}
	}
	return name
}

// failure is the error that a request gets instead of an answer, or nil. The caller holds
// the lock.
func (s *saguaro) failure(req *inferenceRequest, size int) (status int, detail map[string]any) {
	if s.state.Fail != nil {
		return s.state.Fail.Status, s.state.Fail.Error
	}
	limit := s.state.Context
	if own, ok := s.state.Installed[s.model]; ok {
		limit = own.Context
	}
	if prompt := size / 4; s.state.StrictContext && prompt+req.MaxTokens > limit {
		return http.StatusBadRequest, map[string]any{
			"message": "the request is too long", "type": "invalid_request_error", "code": "context_length_exceeded",
			"prompt_tokens": prompt, "max_tokens": req.MaxTokens, "limit": limit,
		}
	}
	return 0, nil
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
		state.Extra = maps.Clone(state.Extra)
		if state.Extra == nil {
			state.Extra = make(map[string]any, len(own.Extra))
		}
		maps.Copy(state.Extra, own.Extra)
	}
	if state.KeepsChats {
		state.Extra = maps.Clone(state.Extra)
		if state.Extra == nil {
			state.Extra = make(map[string]any, 1)
		}
		state.Extra["chats_rev"] = s.rev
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
// With Installed it lists the loaded model, or on request everything it could load. Versions
// without GET /capacity list nothing while they load, and mark a model that is unloaded.
func (srv *mockServer) handleSaguaroModels(w http.ResponseWriter, r *http.Request) {
	state, model, _ := srv.saguaro.current()
	older := !state.Capacity && len(state.Installed) == 0
	if older && (state.Status == "loading" || state.Status == "reloading") {
		writeJSON(w, http.StatusOK, map[string]any{"object": objectList, "data": []any{}})
		return
	}
	if len(state.Installed) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"object": objectList, "data": installedList(&state, model, r.URL.Query().Get("installed") == "1")})
		return
	}
	data := make([]map[string]any, 0, len(srv.cfg.models))
	for i, name := range srv.cfg.models {
		entry := map[string]any{"id": name, "object": objectModel, "owned_by": "saguaro"}
		if i > 0 {
			entry["alias_of"] = srv.cfg.models[0]
		}
		if older && state.Unloaded {
			entry["status"], entry["context_length"] = map[string]any{"value": "unloaded"}, state.Context
			entry["architecture"] = map[string]any{"input_modalities": []string{"text"}, "output_modalities": []string{"text"}}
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
			if len(model.Aliases) > 0 {
				entry["aliases"] = model.Aliases
			}
			maps.Copy(entry, model.Extra)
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

// handleSaguaroCount counts a token for every four bytes.
func (srv *mockServer) handleSaguaroCount(w http.ResponseWriter, r *http.Request) {
	srv.saguaro.mu.Lock()
	able := srv.saguaro.state.CountTokens
	srv.saguaro.mu.Unlock()
	if !able {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"message": "not found"}})
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": len(body) / 4})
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
	if !slices.Contains([]string{"", saguaroRefuseBusy, saguaroRefuseStart, saguaroRefuseExpired, saguaroRefuseSwitch, saguaroRefuseSwitch4}, next.Refuse) || strings.TrimSpace(next.Status) == "" {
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
