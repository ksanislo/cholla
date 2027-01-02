package main

import (
	"bytes"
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
	saguaroRefuseLoad    = "load_right"   // 403 in the same case, as for a key that may not load models
	saguaroRefuseSwitch4 = "switch_1.4.4" // the same as 1.4.4 says it, without a code
)

const (
	saguaroStatusOK     = "ok"
	saguaroStatusFailed = "failed"
	// saguaroStatusDead is a server that is up and healthy while its engine has gone.
	saguaroStatusDead = "dead"

	mockQuant = "mock-q4"

	// keptTags is how many names of a chat are kept.
	keptTags = 4

	// asItIs is the RequestState that gives every request its own state.
	asItIs = "real"
)

// saguaroState is what a test can change on /_mock/saguaro.
type saguaroState struct {
	// Installed makes it a version that switches models by name. The first of --models is
	// loaded at first and should be in here.
	Installed map[string]mockInstalled `json:"installed"`
	// Fail is an answer that replaces those to inference requests, or nil.
	Fail *mockFailure `json:"fail"`
	// RankCeiling is the highest rank that any key may have, nil for no limit.
	RankCeiling *int `json:"rank_ceiling"`
	// Status is what /health reports. Anything but "ok" also turns requests away.
	Status string `json:"status"`
	// Refuse is one of the constants above, or empty.
	Refuse string `json:"refuse"`
	// RequestState makes it a version with GET /requests, which gives this state to all that
	// run, such as "writing" or "paused", or with "real" to each its own.
	RequestState string `json:"request_state"`
	mockCapacity
	// SlowMS is how long the answer to every GET takes, those about its health included.
	SlowMS int `json:"slow_ms"`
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
	// StrictNames refuses a name that no installed model has.
	StrictNames bool `json:"strict_names"`
	// KeepsChats makes it a version that lists the chats it keeps.
	KeepsChats bool `json:"keeps_chats"`
}

// mockChat is an entry of GET /chats. At is where the prompt of the tag's turn ended, in tokens.
type mockChat struct {
	used   time.Time
	Tag    string  `json:"tag"`
	Model  string  `json:"model"`
	Where  string  `json:"where"`
	At     int     `json:"at"`
	Tokens int     `json:"tokens"`
	IdleS  float64 `json:"idle_s"`
	id     int     // the same for all tags of one chat
}

// mockFailure is an error answer. Error is what goes under that name in its body, and
// RetryAfter the header that a refusal of a busy host carries, "" for none.
type mockFailure struct {
	Error      map[string]any `json:"error"`
	RetryAfter string         `json:"retry_after"`
	Status     int            `json:"status"`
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
	// IdleS is left out when it is not set, and the real one if it is negative.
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
	Aliases []string `json:"aliases"`
	Slots   int      `json:"slots"`
	Context int      `json:"context"`
	LoadMS  int      `json:"load_ms"`
	// AdvisedContext is listed only where it is lower than Context.
	AdvisedContext int  `json:"advised_context"`
	NoImages       bool `json:"no_images"`
	// MissingFiles leaves it out of the list, and refuses requests for it.
	MissingFiles bool `json:"missing_files"`
	// Fails makes its load end in the state "failed".
	Fails bool `json:"fails"`
}

// mockLoad is what only a Saguaro 1.4.5 says about its places and its model.
type mockLoad struct {
	started, since       time.Time // of the process and of the load
	state, model         string
	busy, queued, paused int
	slots, size          int
	expiresIn            int
	idle                 int // whole seconds since the last request, or 0 while one runs
}

func (c *mockCapacity) write(w http.ResponseWriter, l *mockLoad) {
	if !c.Capacity {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	slotCounts := map[string]any{"total": l.slots, "busy": l.busy, "advised": l.slots}
	memory := map[string]any{"per_chat": l.size, "advised": l.size}
	body := map[string]any{
		"format": 1, "version": "1.4.5", "started_at": l.started.Unix(), "state": l.state, "queued": l.queued, "paused": l.paused,
		"abilities": map[string]any{"images": !c.NoImages}, "priority_range": []int{0, 9}, "slots": slotCounts, "context": memory,
	}
	switch l.state {
	case "ready":
		body["model"], body["quant"], body["unloads_in_s"] = l.model, mockQuant, nil
		if l.expiresIn > 0 {
			body["unloads_in_s"] = l.expiresIn
		}
	case saguaroStatusFailed:
		body["error"] = map[string]any{"code": "engine_crashed", "message": "the load failed", "at": l.since.Unix()}
	case "loading", "switching":
		body["load"] = map[string]any{"since": l.since.Unix()}
	}
	if c.IdleS != nil {
		body["idle_s"] = *c.IdleS
		if *c.IdleS < 0 {
			body["idle_s"] = l.idle
		}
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
	chats   []mockChat
	// histories are the messages of each kept chat, by its id.
	histories map[int][]json.RawMessage
	// running and ended are the rows of GET /requests, by the number of the request.
	runningRows map[int]map[string]any
	endedRows   []map[string]any
	line        waitingLine
	began       time.Time // the process
	loadBegan   time.Time // the last load, or its failure
	lastEnd     time.Time // of a request
	model       string    // the loaded one
	state       saguaroState
	rev         int64 // of chats
	rowRev      int64 // of endedRows
	active      int
	loads       int
	swaps       int
	seen        int
	mu          sync.Mutex
}

func (s *saguaroState) refusesSwitch() bool {
	return s.Refuse == saguaroRefuseSwitch || s.Refuse == saguaroRefuseLoad || s.Refuse == saguaroRefuseSwitch4
}

func newSaguaro(model string, slots int) *saguaro {
	// The revisions start from the clock, so that none is ever used twice.
	now := time.Now()
	return &saguaro{began: now, loadBegan: now, rev: now.UnixMilli(), rowRev: now.UnixMilli(), line: newWaitingLine(), model: model,
		histories: map[int][]json.RawMessage{}, runningRows: map[int]map[string]any{}, state: saguaroState{Status: saguaroStatusOK, Slots: slots, Context: 131072}}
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
	if status, detail, after := s.failure(&req, len(body)); detail != nil {
		s.mu.Unlock()
		if after != "" {
			w.Header().Set("Retry-After", after)
		}
		writeJSON(w, status, map[string]any{"error": detail})
		return
	}
	newer := s.state.Capacity
	refused := func(detail map[string]any) {
		if newer {
			detail["started"] = false
		}
		writeSaguaroError(w, detail)
	}
	if _, installed := s.state.Installed[req.Model]; installed && req.Model != s.model && s.state.refusesSwitch() {
		detail := map[string]any{
			"message": req.Model + " is installed, but this server does not switch models by request (load-by-name is off)", "type": "invalid_request_error", "saguaro_code": "ERR-6",
		}
		answer := http.StatusConflict
		switch s.state.Refuse {
		case saguaroRefuseSwitch:
			detail["code"] = "model_switch_refused"
		case saguaroRefuseLoad:
			answer, detail["code"] = http.StatusForbidden, "model_load_not_allowed"
			detail["message"] = "this key may not load models"
		}
		s.mu.Unlock()
		writeJSON(w, answer, map[string]any{"error": detail})
		return
	}
	if s.startSwap(req.Model) {
		s.mu.Unlock()
		w.Header().Set("Retry-After", "30")
		refused(map[string]any{"message": "loading model " + req.Model + ": Saguaro starts again with it (a big model takes minutes)", "type": "server_error", "code": "model_loading", "saguaro_code": "ERR-7"})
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
	number, answers := s.seen, s.model
	turn := &mockTurn{began: time.Now(), number: number, rank: rankOf(r.Header)}
	if s.state.RankCeiling != nil {
		turn.rank = min(turn.rank, *s.state.RankCeiling)
	}
	if status == saguaroStatusOK && takes {
		s.beginRow(turn, r.Header, resolveStream(req.Stream, false))
	}
	s.mu.Unlock()

	switch {
	case refuse == saguaroRefuseExpired:
		refused(expiredWait())
		return
	case refuse == saguaroRefuseStart:
		refused(map[string]any{"message": "the model is starting; try again in a moment", "type": "invalid_request_error", "saguaro_code": "ERR-2"})
		return
	case status != saguaroStatusOK || refuse == saguaroRefuseBusy:
		w.Header().Set("Retry-After", "1")
		refused(map[string]any{"message": "the model is loading", "type": "server_error", "code": "model_loading", "saguaro_code": "ERR-7"})
		return
	}
	defer func() {
		s.mu.Lock()
		s.active--
		s.endRow(turn, r.Context().Err() != nil)
		if turn.begun() || !newer {
			s.keepChat(r.Header.Get("X-Saguaro-Chat-Tag"), body)
		}
		s.mu.Unlock()
	}()
	if waiting && resolveStream(req.Stream, false) {
		sendWaiting(w)
	}
	if newer {
		held := &turnWriter{ResponseWriter: w, ctx: r.Context(), s: s, turn: turn, stream: resolveStream(req.Stream, false) && strings.HasPrefix(r.URL.Path, "/v1/")}
		if !held.admitted(r.Header.Get("X-Saguaro-Max-Wait")) {
			return
		}
		w = held
		r.Body = io.NopCloser(bytes.NewReader(namedFor(body, answers)))
	}
	inner(w, r)
}

// beginRow adds a request to the waiting line and to GET /requests. The caller holds the lock.
func (s *saguaro) beginRow(turn *mockTurn, header http.Header, stream bool) {
	row := map[string]any{
		"model": s.model, "rank": turn.rank, "at": turn.began.Unix(), "stream": stream, "images": 0, "prompt_tokens": 1000,
	}
	for name, from := range map[string]string{"id": "X-Saguaro-Request-Id", "client": "X-Saguaro-Client"} {
		if value := header.Get(from); value != "" {
			row[name] = value
		}
	}
	s.runningRows[turn.number], s.line.turns[turn.number] = row, turn
	s.arrange()
}

// arrange gives out the places anew. The caller holds the lock.
func (s *saguaro) arrange() {
	places := s.state.Slots
	if own, ok := s.state.Installed[s.model]; ok {
		places = own.Slots
	}
	if !s.state.Capacity {
		places = len(s.line.turns) + s.state.Busy
	}
	s.line.arrange(places - s.state.Busy)
}

// addProgress completes a row with what is known once something of the prompt was read.
func addProgress(row map[string]any, turn *mockTurn) {
	row["started"] = turn.begun()
	if !turn.begun() {
		return
	}
	row["reused"], row["reused_from"], row["read"], row["output_tokens"], row["tok_s"] = 400, "card", 600, 7, 12.5
	row["wait_s"], row["paused_s"] = turn.first.Sub(turn.began).Seconds(), turn.paused.Seconds()
}

// endRow moves a request to those that have ended. Half its time went into reading, and the
// other half into writing. The caller holds the lock.
func (s *saguaro) endRow(turn *mockTurn, cancelled bool) {
	row, now := s.runningRows[turn.number], time.Now()
	s.lastEnd = now
	delete(s.runningRows, turn.number)
	delete(s.line.turns, turn.number)
	if turn.begun() && !turn.runs {
		turn.paused += now.Sub(turn.pausedAt)
	}
	s.arrange()
	addProgress(row, turn)
	s.rowRev++
	row["rev"], row["state"], row["finish"], row["ended_at"] = s.rowRev, "ended", "stop", now.Unix()
	if cancelled {
		row["finish"] = "cancelled"
	}
	if turn.begun() {
		half := (now.Sub(turn.first) - turn.paused).Seconds() / 2
		row["read_s"], row["write_s"], row["others_running"] = half, half, 0
	}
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
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	complete := err != nil || after >= s.began.UnixMilli()
	live, ended := []map[string]any{}, []map[string]any{}
	for number, row := range s.runningRows {
		turn := s.line.turns[number]
		row = maps.Clone(row)
		addProgress(row, turn)
		switch {
		case s.state.RequestState != asItIs:
			row["state"] = s.state.RequestState
		case turn.runs:
			row["state"] = "writing"
		case turn.begun():
			row["state"] = "paused"
		default:
			row["state"] = "queued"
		}
		live = append(live, row)
	}
	for _, row := range s.endedRows {
		if row["rev"].(int64) > after { //nolint:forcetypeassert,errcheck // set above
			row = maps.Clone(row)
			delete(row, "rev")
			ended = append(ended, row)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rev": s.rowRev, "complete": complete, "live": live, "ended": ended})
}

// keepChat records a conversation under each of its tags. A chat that goes on is known by its
// messages: it gets the new names without a new revision. The caller holds the lock.
func (s *saguaro) keepChat(header string, body []byte) {
	var tags []string
	for tag := range strings.SplitSeq(header, ",") {
		if tag = strings.TrimSpace(tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	if len(tags) == 0 {
		return
	}
	var sent struct {
		Messages []json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(body, &sent)
	id := 0
	for known, history := range s.histories {
		if n := len(history); n > 0 && len(sent.Messages) >= n && len(history) > len(s.histories[id]) &&
			slices.EqualFunc(history, sent.Messages[:n], func(x, y json.RawMessage) bool { return string(x) == string(y) }) {
			id = known
		}
	}
	if !slices.ContainsFunc(s.chats, func(c mockChat) bool { return id != 0 && c.id == id }) {
		s.rev++
		id = s.seen
	}
	s.histories[id] = sent.Messages

	now, tokens := time.Now(), len(body)/4
	next := make([]mockChat, 0, len(s.chats)+len(tags))
	for _, tag := range tags {
		next = append(next, mockChat{Tag: tag, Model: s.model, Where: "card", At: tokens, Tokens: tokens, used: now, id: id})
	}
	kept := len(tags)
	for _, chat := range s.chats {
		if slices.Contains(tags, chat.Tag) {
			continue
		}
		if chat.id == id {
			if kept++; kept > keptTags {
				continue
			}
			chat.Where, chat.Tokens, chat.used = "card", tokens, now
		}
		next = append(next, chat)
	}
	s.chats = next
}

func (srv *mockServer) handleSaguaroChats(w http.ResponseWriter, _ *http.Request) {
	s := srv.saguaro
	s.mu.Lock()
	chats, rev, able := append([]mockChat{}, s.chats...), s.rev, s.state.KeepsChats
	s.mu.Unlock()
	if !able {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	for i := range chats {
		chats[i].IdleS = time.Since(chats[i].used).Seconds()
	}
	slices.SortStableFunc(chats, func(x, y mockChat) int { return y.used.Compare(x.used) })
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
		clear(srv.saguaro.histories)
		for i := range chats {
			chats[i].used = time.Now()
		}
		srv.saguaro.chats = chats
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

// realName resolves an alias, in any case. The caller holds the lock.
func (s *saguaro) realName(name string) string {
	for model, about := range s.state.Installed {
		if strings.EqualFold(model, name) || slices.ContainsFunc(about.Aliases, func(alias string) bool { return strings.EqualFold(alias, name) }) {
			return model
		}
	}
	return name
}

// failure is the error that a request gets instead of an answer, or nil. The caller holds
// the lock.
func (s *saguaro) failure(req *inferenceRequest, size int) (status int, detail map[string]any, after string) {
	if fail := s.state.Fail; fail != nil {
		return fail.Status, fail.Error, fail.RetryAfter
	}
	if about, known := s.state.Installed[req.Model]; (known && about.MissingFiles) || (!known && len(s.state.Installed) > 0 && s.state.StrictNames) {
		return http.StatusNotFound, map[string]any{
			"message": "model '" + req.Model + "' not found", "type": "invalid_request_error", "code": "model_not_found", "saguaro_code": "ERR-5",
		}, ""
	}
	limit := s.state.Context
	if own, ok := s.state.Installed[s.model]; ok {
		limit = own.Context
	}
	if prompt := size / 4; s.state.StrictContext && prompt+req.MaxTokens > limit {
		detail = map[string]any{
			"message": "the request is too long", "type": "invalid_request_error", "code": "context_length_exceeded", "saguaro_code": "ERR-1",
			"prompt_tokens": prompt, "limit": limit,
		}
		if req.MaxTokens > 0 {
			detail["max_tokens"] = req.MaxTokens
		}
		return http.StatusBadRequest, detail, ""
	}
	return 0, nil, ""
}

// startSwap begins to load an installed model that is not the loaded one. The caller holds
// the lock.
func (s *saguaro) startSwap(model string) bool {
	next, ok := s.state.Installed[model]
	if !ok || model == s.model || s.state.Status != saguaroStatusOK {
		return false
	}
	s.state.Status, s.state.Target, s.loadBegan = "switching", model, time.Now()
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
			s.state.Status, s.state.Target, s.loadBegan = saguaroStatusFailed, "", time.Now()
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

// slowGet holds up a question about the host, as a slow or busy one does.
func (s *saguaro) slowGet(r *http.Request) {
	s.mu.Lock()
	wait := time.Duration(s.state.SlowMS) * time.Millisecond
	s.mu.Unlock()
	if r.Method != http.MethodGet || wait <= 0 {
		return
	}
	select {
	case <-time.After(wait):
	case <-r.Context().Done():
	}
}

// current returns the state with the numbers of the loaded model, and its name. busy counts the
// requests that wait as well.
func (s *saguaro) current() (state saguaroState, model string, busy int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state = s.state
	if own, ok := state.Installed[s.model]; ok {
		state.Slots, state.Context, state.AdvisedContext, state.NoImages = own.Slots, own.Context, own.AdvisedContext, own.NoImages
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

func expiredWait() map[string]any {
	return map[string]any{"message": "the inference queue wait deadline expired; retry later", "type": "server_error", "code": "wait_expired", "saguaro_code": "ERR-10"}
}

// namedFor puts the real name of the model into a request, so that the answer has it.
func namedFor(body []byte, model string) []byte {
	var fields map[string]any
	if json.Unmarshal(body, &fields) != nil {
		return body
	}
	fields["model"] = model
	named, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return named
}

func writeSaguaroError(w http.ResponseWriter, detail map[string]any) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": detail})
}

func (srv *mockServer) handleSaguaroHealth(w http.ResponseWriter, _ *http.Request) {
	state, model, _ := srv.saguaro.current()
	code := http.StatusOK
	if state.Status == saguaroStatusDead {
		state.Status = saguaroStatusOK
	}
	if state.Status == "loading" || state.Status == saguaroStatusFailed {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": state.Status, "model": model, "unloaded": state.Unloaded, "model_quant": mockQuant})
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
		if model.MissingFiles {
			continue
		}
		entry := map[string]any{"id": name, "object": objectModel, "owned_by": "saguaro"}
		if all {
			entry["loaded"], entry["context_length"] = name == loaded && !state.Unloaded, model.Context
			entry["slots"], entry["images"], entry["quant"], entry["load_s"] = model.Slots, !model.NoImages, mockQuant, float64(model.LoadMS)/1000
			entry["params"], entry["size_bytes"] = "35B", 21_000_000_000
			if advised := model.AdvisedContext; advised > 0 && advised < model.Context {
				entry["context_advised"] = advised
			}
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
		slots = slotList(state.Slots, min(busy, state.Slots), state.Context)
	}
	writeJSON(w, http.StatusOK, slots)
}

func (srv *mockServer) handleSaguaroCapacity(w http.ResponseWriter, _ *http.Request) {
	state, model, _ := srv.saguaro.current()
	status := state.Status
	switch {
	case status == saguaroStatusOK && state.Unloaded:
		status = "unloaded"
	case status == saguaroStatusOK:
		status = "ready"
	case status == saguaroStatusDead:
		status = saguaroStatusFailed
	}
	s := srv.saguaro
	s.mu.Lock()
	running, queued, paused := s.line.counts()
	load := mockLoad{
		state: status, model: model, started: s.began, since: s.loadBegan, slots: state.Slots, size: state.Context, expiresIn: state.ExpiresIn,
		busy: min(state.Slots, running+state.Busy), queued: queued, paused: paused,
	}
	if running+state.Busy+queued+paused == 0 {
		load.idle = int(time.Since(slices.MaxFunc([]time.Time{s.began, s.loadBegan, s.lastEnd}, time.Time.Compare)).Seconds())
	}
	s.mu.Unlock()
	state.write(w, &load)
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
	if !slices.Contains([]string{"", saguaroRefuseBusy, saguaroRefuseStart, saguaroRefuseExpired, saguaroRefuseSwitch, saguaroRefuseLoad, saguaroRefuseSwitch4}, next.Refuse) || strings.TrimSpace(next.Status) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown status or refuse"})
		return
	}
	if next.Status != srv.saguaro.state.Status {
		srv.saguaro.loadBegan = time.Now()
	}
	srv.saguaro.state = next
	srv.saguaro.arrange()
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
