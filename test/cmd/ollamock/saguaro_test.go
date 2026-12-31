package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSaguaroMode(t *testing.T) {
	h := newServer(serverConfig{name: "s", models: []string{"m", "default"}, saguaroSlots: 2, streamChunks: 1}).handler()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
	want := func(w *httptest.ResponseRecorder, code int, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(w.Body.String(), part) {
				t.Errorf("body %s lacks %s", w.Body, part)
			}
		}
		if w.Code != code {
			t.Errorf("status %d, want %d", w.Code, code)
		}
	}
	const chat = `{"model":"anything","messages":[{"role":"user","content":"hi"}]}`

	want(do("GET", "/health", ""), http.StatusOK, `"status":"ok"`, `"model":"m"`, `"unloaded":false`)
	want(do("GET", "/v1/models", ""), http.StatusOK, `"alias_of":"m"`)

	do("POST", "/_mock/saguaro", `{"unloaded":true,"busy":1}`)
	want(do("GET", "/slots", ""), http.StatusOK, `[]`)
	want(do("GET", "/api/ps", ""), http.StatusOK, `"models":[]`)
	want(do("GET", "/v1/models?installed=1", ""), http.StatusOK, `"id":"m"`, `"id":"default"`, `"status":{"value":"unloaded"}`, `"context_length"`, `"architecture"`)
	want(do("POST", "/v1/chat/completions", chat), http.StatusOK)
	want(do("GET", "/_mock/stats", ""), http.StatusOK, `"loads":1`)
	want(do("GET", "/slots", ""), http.StatusOK, `"is_processing":true`, `"is_processing":false`)

	do("POST", "/_mock/saguaro", `{"status":"loading"}`)
	want(do("GET", "/health", ""), http.StatusServiceUnavailable, `"loading"`)
	want(do("GET", "/v1/models", ""), http.StatusOK, `"data":[]`)
	if w := do("POST", "/v1/messages", chat); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("loading: %d %v", w.Code, w.Header())
	}
	do("POST", "/_mock/saguaro", `{"status":"ok","refuse":"wait_expired"}`)
	if w := do("POST", "/v1/messages", chat); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" {
		t.Errorf("wait_expired: %d %v", w.Code, w.Header())
	}
	want(do("POST", "/_mock/saguaro", `{"refuse":"x"}`), http.StatusBadRequest)

	do("POST", "/_mock/saguaro", `{"refuse":"","capacity":true,"idle_s":5,"installed":{"m":{"slots":1},"n":{"slots":3,"no_images":true},"bad":{"fails":true}}}`)
	want(do("GET", "/v1/models?installed=1", ""), http.StatusOK, `"id":"n"`, `"loaded":false`)
	settled := func(state string) {
		t.Helper()
		for range 200 {
			if w := do("GET", "/capacity", ""); strings.Contains(w.Body.String(), state) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("never %s: %s", state, do("GET", "/capacity", "").Body)
	}
	want(do("POST", "/v1/messages", `{"model":"n"}`), http.StatusServiceUnavailable, "loading model n")
	settled(`"state":"ready"`)
	want(do("GET", "/capacity", ""), http.StatusOK, `"model":"n"`, `"total":3`, `"images":false`, `"idle_s":5`)
	want(do("POST", "/v1/messages", `{"model":"bad"}`), http.StatusServiceUnavailable)
	settled(`"state":"failed"`)
}

type mockAnswer struct {
	body   io.ReadCloser
	status int
}

// newSaguaro145 starts one with a single place, whose streams last a minute. ask posts to a path with headers in pairs, get
// decodes an answer.
func newSaguaro145(t *testing.T, state string) (ask func(path, body string, headers ...string) mockAnswer, get func(path string) map[string]any) {
	t.Helper()
	server := httptest.NewServer(newServer(serverConfig{name: "s", models: []string{"m"}, saguaroSlots: 1, streamChunks: 60, tps: 1}).handler())
	t.Cleanup(server.Close)
	ask = func(path, body string, headers ...string) mockAnswer {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for pair := range slices.Chunk(headers, 2) {
			req.Header.Set(pair[0], pair[1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return mockAnswer{resp.Body, resp.StatusCode}
	}
	get = func(path string) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var answer map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	_ = ask("/_mock/saguaro", state).body.Close()
	return ask, get
}

func TestSaguaro145_Facts(t *testing.T) {
	ask, get := newSaguaro145(t, `{"capacity":true,"strict_names":true,"installed":{"m":{"slots":1,"context":100,"aliases":["Nick"]},"n":{"slots":3,"context":100,"advised_context":50},"gone":{"missing_files":true}}}`)
	refusal := func(body string) (int, map[string]any) {
		resp := ask("/v1/chat/completions", body)
		var answer struct {
			Error map[string]any `json:"error"`
		}
		_ = json.NewDecoder(resp.body).Decode(&answer)
		return resp.status, answer.Error
	}
	capacity := get("/capacity")
	if capacity["model"] != "m" || capacity["unloads_in_s"] != nil || capacity["priority_range"] == nil {
		t.Errorf("ready: %v", capacity)
	}
	for _, name := range []string{"M", "nick"} {
		text, _ := io.ReadAll(ask("/v1/chat/completions", `{"model":"`+name+`"}`).body)
		if !strings.Contains(string(text), `"model":"m"`) {
			t.Errorf("%s: %s", name, text)
		}
	}
	for _, name := range []string{"gone", "unknown"} {
		if status, detail := refusal(`{"model":"` + name + `"}`); status != http.StatusNotFound || detail["code"] != "model_not_found" {
			t.Errorf("%s: %d %v", name, status, detail)
		}
	}
	entries := map[string]map[string]any{}
	for _, entry := range get("/v1/models?installed=1")["data"].([]any) {
		about := entry.(map[string]any)
		entries[about["id"].(string)] = about
	}
	if _, listed := entries["m"]["context_advised"]; listed || entries["n"]["context_advised"] != 50.0 || len(entries) != 2 {
		t.Errorf("installed: %v", entries)
	}
	ask("/_mock/saguaro", `{"unloaded":true}`)
	capacity = get("/capacity")
	if _, named := capacity["model"]; named || capacity["state"] != "unloaded" {
		t.Errorf("unloaded: %v", capacity)
	}
	if status, detail := refusal(`{"model":"n"}`); status != http.StatusServiceUnavailable || detail["started"] != false {
		t.Errorf("a switch: %d %v", status, detail)
	}
}

func TestSaguaro145_WaitingLine(t *testing.T) {
	ask, get := newSaguaro145(t, `{"capacity":true,"request_state":"real"}`)
	const stream = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	places := func(busy, queued, paused float64) {
		t.Helper()
		capacity := get("/capacity")
		if capacity["slots"].(map[string]any)["busy"] != busy || capacity["queued"] != queued || capacity["paused"] != paused {
			t.Errorf("want %v busy, %v queued, %v paused: %v", busy, queued, paused, capacity)
		}
	}
	first := ask("/v1/chat/completions", stream, "X-Saguaro-Rank", "5", "X-Saguaro-Request-Id", "first")
	places(1, 0, 0)

	equal := ask("/v1/chat/completions", stream, "X-Saguaro-Request-Id", "equal")
	line, _ := bufio.NewReader(equal.body).ReadString('\n')
	if !strings.HasPrefix(line, ": saguaro waiting started=false") {
		t.Errorf("a request in line hears %q", line)
	}
	places(1, 1, 0)

	expired := ask("/v1/chat/completions", `{"model":"m"}`, "X-Saguaro-Max-Wait", "0.1")
	if text, _ := io.ReadAll(expired.body); expired.status != http.StatusServiceUnavailable || !strings.Contains(string(text), `"started":false`) {
		t.Errorf("a wait that ran out: %d %s", expired.status, text)
	}

	higher := ask("/v1/chat/completions", stream, "X-Saguaro-Rank", "8", "X-Saguaro-Priority", "low")
	places(1, 1, 1)
	states := map[any]any{}
	for _, row := range get("/requests")["live"].([]any) {
		about := row.(map[string]any)
		states[about["id"]] = about["state"]
	}
	if states["first"] != "paused" || states["equal"] != "queued" || states[nil] != "writing" {
		t.Errorf("states: %v", states)
	}
	_ = higher.body.Close()
	_ = first.body.Close()
	rest := make(chan string, 1)
	go func() {
		text := make([]byte, 200)
		n, _ := io.ReadAtLeast(equal.body, text, 20)
		rest <- string(text[:n])
	}()
	select {
	case text := <-rest:
		if !strings.Contains(text, "running") {
			t.Errorf("then %q", text)
		}
	case <-time.After(10 * time.Second):
		t.Error("its turn never came")
	}
}

func TestSaguaro145_Chats(t *testing.T) {
	ask, get := newSaguaro145(t, `{"capacity":true,"keeps_chats":true}`)
	say := func(tag, messages string) any {
		resp := ask("/v1/chat/completions", `{"model":"m","messages":[`+messages+`]}`, "X-Saguaro-Chat-Tag", tag)
		_, _ = io.Copy(io.Discard, resp.body)
		time.Sleep(50 * time.Millisecond) // it is kept just after the answer
		return get("/capacity")["chats_rev"]
	}
	const one, two = `{"role":"user","content":"one"}`, `{"role":"user","content":"two"}`
	first := say("a", one)
	if again := say("b", one+","+two); again != first {
		t.Errorf("a new turn changed the revision: %v, %v", first, again)
	}
	chats := get("/chats")["chats"].([]any)
	if len(chats) != 2 || chats[1].(map[string]any)["at"].(float64) >= chats[1].(map[string]any)["tokens"].(float64) {
		t.Errorf("two names of one chat, the older one with less of it: %v", chats)
	}
	if other := say("c", two); other == first {
		t.Error("a new chat has to change the revision")
	}
}
