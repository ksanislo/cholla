package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	want(do("POST", "/v1/chat/completions", chat), http.StatusOK)
	want(do("GET", "/_mock/stats", ""), http.StatusOK, `"loads":1`)
	want(do("GET", "/slots", ""), http.StatusOK, `"is_processing":true`, `"is_processing":false`)

	do("POST", "/_mock/saguaro", `{"status":"loading"}`)
	want(do("GET", "/health", ""), http.StatusServiceUnavailable, `"loading"`)
	if w := do("POST", "/v1/messages", chat); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("loading: %d %v", w.Code, w.Header())
	}
	do("POST", "/_mock/saguaro", `{"status":"ok","refuse":"wait_expired"}`)
	if w := do("POST", "/v1/messages", chat); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "" {
		t.Errorf("wait_expired: %d %v", w.Code, w.Header())
	}
	want(do("POST", "/_mock/saguaro", `{"refuse":"x"}`), http.StatusBadRequest)
}
