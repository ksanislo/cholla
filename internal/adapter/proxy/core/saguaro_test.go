package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

// saidTrue and saidFalse are the words of the "started" field of a refusal, notSaid the
// refusal of a host that does not say, as those before 1.4.5 do not.
const (
	saidTrue  = "true"
	saidFalse = "false"
	notSaid   = ""
)

// The codes that 1.4.5-beta.3 gives, and one that no version knows.
const (
	noRoomCode   = "model_loading"
	switchedCode = "model_switched"
	stoppingCode = "server_stopping"
	crashedCode  = "engine_crashed"
	laterCode    = "something_new"
)

// refusal makes the error body of 1.4.5-beta.3 for one of its codes, with the word that says
// whether the request had begun. notSaid leaves that word out, as a host before 1.4.5 does.
func refusal(code, word string) string {
	said := ""
	if word != notSaid {
		said = `,"started":` + word
	}
	return `{"error":{"code":"` + code + `","message":"what ` + code + ` means, in words","retryable":true` + said + `}}`
}

func TestDeclined_Saguaro(t *testing.T) {
	const tooLong = `{"error":{"code":"context_length_exceeded","prompt_tokens":900,"max_tokens":200,"limit":1000}}`
	for _, tt := range []struct {
		name, body string
		retryAfter string
		status     int
		want       error
	}{
		{name: "not started", status: 500, body: `{"error":{"started":false}}`, want: ErrNotStarted},
		{name: "not started, later", status: 503, retryAfter: "5", body: `{"error":{"started":false}}`, want: ErrUnavailable},
		{name: "started", status: 503, retryAfter: "5", body: `{"error":{"started":true}}`},
		{name: "does not say", status: 503, retryAfter: "5", body: `{"error":{}}`},
		{name: "says it without a value", status: 503, retryAfter: "5", body: `{"error":{"code":"model_loading","started":null}}`},
		{name: "stalled, as 1.4.4 says it", status: 503, retryAfter: "5", body: `{"error":{"message":"the engine said nothing for 600 s and used no CPU, disk or GPU in that time, so it was stuck and has been ended (SAGUARO_ENGINE_STALL_S sets this, 0 = off); the next request restarts it","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`},
		{name: "shut down halfway, as 1.4.4 says it", status: 503, retryAfter: "5", body: `{"error":{"message":"stopped: the server is shutting down","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`},
		{name: "no memory halfway, as 1.4.4 says it", status: 503, retryAfter: "5", body: `{"error":{"message":"the engine refused this conversation's memory 3 times in a row with nothing running to give memory back and its give-way exhausted","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`},
		{name: "a load, as 1.4.4 says it", status: 503, retryAfter: "30", body: `{"error":{"message":"loading model m: Saguaro starts again with it (a big model takes minutes); retry this request, GET /v1/models shows when it is loaded","type":"server_error","code":"model_loading","saguaro_code":"ERR-7","loading":"m:latest"}}`, want: ErrUnavailable},
		{name: "still loading, as 1.4.4 says it", status: 503, retryAfter: "5", body: `{"error":{"message":"the model is loading","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`, want: ErrUnavailable},
		{name: "reloading, as 1.4.4 says it", status: 503, retryAfter: "30", body: `{"error":{"message":"the model is reloading with a new context size; try again in a minute","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`, want: ErrUnavailable},
		{name: "updating, as 1.4.4 says it", status: 503, retryAfter: "30", body: `{"error":{"message":"Saguaro is updating and starts again in a few minutes","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`, want: ErrUnavailable},
		{name: "a full card, as 1.4.4 says it", status: 503, body: `{"error":{"message":"card 0 has 900 MiB free and the load needs 20000 MiB of it: card in use by another program","type":"server_error","code":"model_loading","saguaro_code":"ERR-7"}}`, want: ErrUnavailable},
		{name: "a full card halfway", status: 503, retryAfter: "5", body: `{"error":{"message":"card 0 has no VRAM left for a prompt read, 90 MiB free (out of memory)","code":"model_loading"}}`},
		{name: "the text comes later", status: 503, retryAfter: "5", body: `{"error":{"message":"the engine stopped; the model is loading","code":"model_loading"}}`},
		{name: "starting, as 1.4.4 says it", status: 503, body: `{"error": {"message": "the model is starting; try again in a moment", "type": "invalid_request_error", "saguaro_code": "ERR-2"}}`, want: ErrUnavailable},
		{name: "loading without a Retry-After", status: 503, body: `{"error":{"code":"model_loading","started":false}}`, want: ErrUnavailable},
		{name: "only the code says loading", status: 503, body: `{"error":{"code":"model_loading","saguaro_code":"ERR-7"}}`},
		{name: "loading, but it had started", status: 503, body: `{"error":{"code":"model_loading","started":true}}`},
		{name: "crashed without a Retry-After", status: 503, body: `{"error":{"message":"the engine stopped unexpectedly","code":"model_loading"}}`},
		{name: "crashed, by its code", status: 503, retryAfter: "5", body: `{"error":{"message":"the engine ended","code":"engine_crashed","started":false}}`},
		{name: "a 503 about something else", status: 503, body: `{"error":{"message":"vision embeddings could not be prepared. Retry the request."}}`},
		{name: "does not say, 500", status: 500, body: `{"error":{}}`},
		{name: "the client's own deadline", status: 503, body: `{"error":{"code":"wait_expired","started":false}}`},
		{name: "too long", status: 400, body: tooLong, want: ErrTooLong},
		{name: "another 400", status: 400, body: `{"error":{"code":"bad"}}`},
		{name: "its cards are reserved", status: 503, retryAfter: "60", body: `{"error":{"code":"cards_held","started":false}}`, want: ErrCardsHeld},
		{name: "the same without a word on the start", status: 503, retryAfter: "60", body: `{"error":{"code":"cards_held"}}`, want: ErrCardsHeld},
		{name: "reserved after the start", status: 503, retryAfter: "60", body: `{"error":{"code":"cards_held","started":true}}`},
		{name: "reserved, as 1.4.4 says it", status: 404, body: `{"error":{"message":"not now - cards held for testing by somebody until 23:45: a measurement; the model running stays as it is","type":"invalid_request_error","saguaro_code":"ERR-5"}}`, want: ErrCardsHeld},
		{name: "a 404 as 1.4.4 says it", status: 404, body: `{"error":{"message":"not found","type":"invalid_request_error","saguaro_code":"ERR-5"}}`},
		{name: "no such model", status: 404, body: `{"error":{"code":"model_not_found"}}`, want: ErrNoSuchModel},
		{name: "another 404", status: 404, body: `not found`},
		{name: "a page", status: 500, body: strings.Repeat("x", maxRefusalBody+1)},

		// What 1.4.5-beta.3 adds. "started" is the only word that decides, so the three
		// cases of each code behave as it says, and no code changes that.
		{name: "no room on the card", status: 503, retryAfter: "5", body: refusal(noRoomCode, saidFalse), want: ErrUnavailable},
		{name: "no room on the card, after the start", status: 503, retryAfter: "5", body: refusal(noRoomCode, saidTrue)},
		{name: "no room on the card, without a word", status: 503, retryAfter: "5", body: refusal(noRoomCode, notSaid)},
		{name: "the model is switched for another", status: 503, retryAfter: "5", body: refusal(switchedCode, saidFalse), want: ErrUnavailable},
		{name: "the model is switched for another, after the start", status: 503, retryAfter: "5", body: refusal(switchedCode, saidTrue)},
		{name: "the model is switched for another, without a word", status: 503, retryAfter: "5", body: refusal(switchedCode, notSaid)},
		{name: "the program is stopping", status: 503, retryAfter: "5", body: refusal(stoppingCode, saidFalse), want: ErrUnavailable},
		{name: "the program is stopping, after the start", status: 503, retryAfter: "5", body: refusal(stoppingCode, saidTrue)},
		{name: "the program is stopping, without a word", status: 503, retryAfter: "5", body: refusal(stoppingCode, notSaid)},
		{name: "the engine crashed", status: 503, retryAfter: "5", body: refusal(crashedCode, saidFalse)},
		{name: "the engine crashed, after the start", status: 503, retryAfter: "5", body: refusal(crashedCode, saidTrue)},
		{name: "the engine crashed, without a word", status: 503, retryAfter: "5", body: refusal(crashedCode, notSaid)},
		{name: "a code of a later version", status: 503, retryAfter: "5", body: refusal(laterCode, saidFalse), want: ErrUnavailable},
		{name: "a code of a later version, after the start", status: 503, retryAfter: "5", body: refusal(laterCode, saidTrue)},
		{name: "a code of a later version, without a word", status: 503, retryAfter: "5", body: refusal(laterCode, notSaid)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
			resp := answer(tt.status, tt.retryAfter, tt.body)
			defer func() { _ = resp.Body.Close() }()
			resp.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
			SetReplayableBody(resp.Request, []byte("{}"))
			err := retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(resp, host)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want == nil {
				if left, _ := io.ReadAll(resp.Body); string(left) != tt.body {
					t.Errorf("%d of %d bytes left to relay", len(left), len(tt.body))
				}
			}
			if host.Availability.TakeListingWanted() != errors.Is(tt.want, ErrNoSuchModel) {
				t.Error("the list is read again only when it was wrong")
			}
			other := &domain.Endpoint{Name: "v", Type: "vllm"}
			again := answer(tt.status, "", tt.body)
			defer func() { _ = again.Body.Close() }()
			if retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(again, other) != nil {
				t.Error("other backends mean something else")
			}
		})
	}
}

// A refusal of one of the errors of 1.4.5-beta.3 keeps what the host said: its own status, its
// Retry-After and its body, and no host having had the request, so that a gateway calling this
// one may try elsewhere and its client gets one clear 503.
func TestSaguaroRefusal_KeepsItsMeaning(t *testing.T) {
	host := &domain.Endpoint{Name: "s", URLString: "http://s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	host.Availability.SetInstalled([]domain.InstalledModel{{Name: "m", Loaded: true}})
	// What the host reports of what it has loaded is what keeps this from being taken for a
	// load of the model. When the report is older than backendMaxAge the installed list's
	// own Loaded word stands in for it (TestNoteLoad_NoRoomOnTheCard).
	host.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"m"}})
	stats := &ports.RequestStats{Model: "m"}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	err := retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r,
		[]*domain.Endpoint{host}, &firstSelector{}, stats,
		func(_ context.Context, _ http.ResponseWriter, req *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			resp := answer(http.StatusServiceUnavailable, "5", refusal(noRoomCode, saidFalse))
			defer func() { _ = resp.Body.Close() }()
			resp.Request = req
			return retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(resp, e)
		})

	refused, ok := errors.AsType[*RefusalError](err)
	if !ok {
		t.Fatalf("got %v, want the host's own refusal", err)
	}
	if !errors.Is(err, ErrUnavailable) || refused.Status != http.StatusServiceUnavailable {
		t.Errorf("got %v at %d", err, refused.Status)
	}
	if got := refused.Header.Get(headerRetryAfter); got != "5" {
		t.Errorf("Retry-After %q, want the one the host asked for", got)
	}
	if string(refused.Body) != refusal(noRoomCode, saidFalse) {
		t.Errorf("the body is %q", refused.Body)
	}
	if stats.Attempted {
		t.Error("no host had the request, so a calling gateway may try elsewhere")
	}
	if host.Availability.Swapping() || len(host.Availability.Holds()) > 0 {
		t.Error("nothing is expected of the host now")
	}

	// The same, seen from the gateway that calls this one: its mark is what says that no host
	// there had the request, and the wait it asked for is kept.
	peer := &domain.Endpoint{Name: "p", URLString: "http://p", Peer: true}
	got := answer(http.StatusServiceUnavailable, "9", `{"error":{"message":"every host is full"}}`)
	defer func() { _ = got.Body.Close() }()
	got.Header.Set(constants.HeaderXOllaUnserved, "true")
	kept := retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(got, peer)
	if !errors.Is(kept, ErrPeerUnserved) {
		t.Errorf("got %v, want the peer's refusal", kept)
	}
	peerRefusal, ok := errors.AsType[*RefusalError](kept)
	if !ok {
		t.Fatalf("got %v, want the peer's refusal", kept)
	}
	if after := peerRefusal.Header.Get(headerRetryAfter); after != "9" {
		t.Errorf("Retry-After %q is lost", after)
	}
}

// A Saguaro that does not switch for a request says so with a 409. Another host may have the
// model, and waiting for this one does not help.
func TestSaguaroWontSwitch(t *testing.T) {
	const pinned = `{"error":{"message":"big.json is installed, but this server is pinned to small.json: a request cannot switch the model","type":"invalid_request_error","saguaro_code":"ERR-6"}}`
	const inUse = `{"error":{"message":"a request is running or waiting; unload when idle","type":"invalid_request_error","saguaro_code":"ERR-6"}}`
	host := &domain.Endpoint{Name: "s", URLString: "http://s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	declined := func(path, sent, body string, endpoint *domain.Endpoint) error {
		resp := answer(http.StatusConflict, "", body)
		defer func() { _ = resp.Body.Close() }()
		resp.Request = httptest.NewRequest(http.MethodPost, path, http.NoBody)
		SetReplayableBody(resp.Request, []byte(sent))
		return retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(resp, endpoint)
	}
	for _, tt := range []struct {
		name, path, sent, body string
		want                   error
	}{
		{"chat", "/v1/chat/completions", "{}", pinned, ErrWontSwitch},
		{"Ollama's API", "/api/chat", `{"messages":[{}]}`, pinned, ErrWontSwitch},
		{"in the shape of Ollama's errors", "/api/chat", `{"messages":[{}]}`, `{"error":"x"}`, ErrWontSwitch},
		{"a first answer", "/v1/responses", `{"previous_response_id":null}`, pinned, ErrWontSwitch},
		{"an answer of its own to continue", "/v1/responses", `{"previous_response_id":"r1"}`, `{"error":{"message":"in any words"}}`, nil},
		{"unloading by hand", "/models/unload", "{}", inUse, nil},
		{"unloading with Ollama's API", "/api/generate", `{"model":"m","keep_alive":0}`, inUse, nil},
		{"and as a chat", "/api/chat", `{"model":"m","messages":[],"keep_alive":"0s"}`, inUse, nil},
		{"loading", "/api/generate", `{"model":"m","keep_alive":"5m"}`, pinned, ErrWontSwitch},
		{"loading for the usual time", "/api/chat", `{"model":"m"}`, pinned, ErrWontSwitch},
		{"text, and unloading after it", "/api/generate", `{"model":"m","prompt":"x","keep_alive":0}`, pinned, ErrWontSwitch},
		{"a chat, and unloading after it", "/api/chat", `{"model":"m","messages":[{}],"keep_alive":0}`, pinned, ErrWontSwitch},
		{"the code of 1.4.5", "/v1/chat/completions", "{}", `{"error":{"code":"model_switch_refused","message":"x"}}`, ErrWontSwitch},
		{"an answer to continue, with the code", "/v1/responses", `{"previous_response_id":"r1"}`, `{"error":{"code":"model_switch_refused"}}`, nil},
		{"but not about loading", "/models/load", "{}", `{"error":{"code":"model_switch_refused"}}`, nil},
		{"another code", "/v1/chat/completions", "{}", `{"error":{"code":"other","message":"big is installed"}}`, nil},
		{"a body that says nothing", "/v1/responses", "?", pinned, nil},
	} {
		if err := declined(tt.path, tt.sent, tt.body, host); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
		}
	}
	if err := declined("/v1/messages", "{}", pinned, &domain.Endpoint{Name: "v", Type: "vllm"}); err != nil {
		t.Errorf("other backends mean something else: %v", err)
	}

	run := func(endpoints ...*domain.Endpoint) (tried []string, err error) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
		policy := proxyconfig.RetryPolicy{UnavailableWait: time.Minute}
		err = retryHandlerWith(policy).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, &ports.RequestStats{Model: "big"},
			func(_ context.Context, _ http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
				tried = append(tried, e.Name)
				if e == host {
					return declined("/v1/chat/completions", "{}", pinned, e)
				}
				return nil
			})
		return tried, err
	}
	if tried, err := run(host, &domain.Endpoint{Name: "off", URLString: "http://off", Status: domain.StatusOffline},
		&domain.Endpoint{Name: "b", URLString: "http://b", Status: domain.StatusHealthy}); err != nil || strings.Join(tried, " ") != "s b" {
		t.Errorf("tried %v: %v", tried, err)
	}
	tried, err := run(host)
	refusal, ok := errors.AsType[*RefusalError](err)
	if !ok || refusal.Status != http.StatusConflict || string(refusal.Body) != pinned || len(tried) != 1 {
		t.Errorf("tried %v: %v", tried, err)
	}
	if host.Availability.Swapping() {
		t.Error("it is not loading the model")
	}
	if !host.Availability.DeclinedLoadSince("Big", time.Now().Add(-time.Minute)) || host.Availability.DeclinedLoadSince("small", time.Time{}) {
		t.Error("whoever expects the load has to learn that there is none")
	}
}

// A key without the right to load models is the same for the request, but the operator has to
// hear of it. Any other 403 is about the caller.
func TestSaguaroNoLoadRight(t *testing.T) {
	var log bytes.Buffer
	h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(&log, nil))))
	const mayNot = `{"error":{"code":"model_load_not_allowed","message":"x"}}`
	for _, tt := range []struct {
		name, path, sent, body, client string
		want                           error
		warned                         int // so far
	}{
		{"another right", "/v1/chat/completions", "{}", `{"error":{"code":"model_manage_not_allowed"}}`, "", nil, 0},
		{"no code", "/v1/chat/completions", "{}", `{"error":{"message":"no"}}`, "", nil, 0},
		{"the code of the 409", "/v1/chat/completions", "{}", `{"error":{"code":"model_switch_refused"}}`, "", nil, 0},
		{"loading by hand", "/models/load", "{}", mayNot, "", nil, 0},
		{"an answer to continue", "/v1/responses", `{"previous_response_id":"r1"}`, mayNot, "", nil, 1},
		{"chat", "/v1/chat/completions", "{}", mayNot, "", ErrWontSwitch, 1},
		{"a client with the same key", "/v1/chat/completions", "{}", mayNot, "shares", ErrWontSwitch, 1},
		{"a client with its own", "/v1/chat/completions", "{}", mayNot, "own", ErrWontSwitch, 2},
		{"and again", "/v1/messages", "{}", mayNot, "own", ErrWontSwitch, 2},
	} {
		host := &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
		resp := answer(http.StatusForbidden, "", tt.body)
		resp.Request = httptest.NewRequest(http.MethodPost, tt.path, http.NoBody)
		if tt.client != "" {
			client := &domain.Client{Name: tt.client, Keychain: map[string]domain.ClientCredential{"s": {Shared: tt.client == "shares"}}}
			resp.Request = resp.Request.WithContext(domain.WithClient(t.Context(), client))
		}
		SetReplayableBody(resp.Request, []byte(tt.sent))
		if err := h.Declined(resp, host); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
		}
		if left, _ := io.ReadAll(resp.Body); tt.want == nil && string(left) != tt.body {
			t.Errorf("%s: %q left to relay", tt.name, left)
		}
		_ = resp.Body.Close()
		if got := strings.Count(log.String(), "level=WARN"); got != tt.warned {
			t.Errorf("%s: %d warnings, want %d", tt.name, got, tt.warned)
		}
	}
}

// Another host cannot know an answer that this one keeps, reserved cards or not.
func TestSaguaroCardsHeld_TiedToHost(t *testing.T) {
	host := &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
	for _, held := range []struct {
		status           int
		retryAfter, body string
	}{
		{http.StatusNotFound, "", `{"error":{"message":"not now - cards held for testing; the model running stays as it is","type":"invalid_request_error"}}`},
		{http.StatusServiceUnavailable, "60", `{"error":{"code":"cards_held","started":false}}`},
	} {
		began := time.Now()
		for _, tt := range []struct {
			path, sent string
			want       error
		}{
			{"/v1/responses", `{"model":"Big","previous_response_id":"r1"}`, nil},
			{"/v1/responses", `{"input":"x"}`, ErrCardsHeld},
			{"/api/generate", `{"model":"m","keep_alive":0}`, nil},
			{"/v1/chat/completions", `{"messages":[{}]}`, ErrCardsHeld},
		} {
			resp := answer(held.status, held.retryAfter, held.body)
			resp.Request = httptest.NewRequest(http.MethodPost, tt.path, http.NoBody)
			SetReplayableBody(resp.Request, []byte(tt.sent))
			if err := retryHandlerWith(proxyconfig.RetryPolicy{}).Declined(resp, host); !errors.Is(err, tt.want) {
				t.Errorf("%d to %s %s: %v, want %v", held.status, tt.path, tt.sent, err, tt.want)
			}
			if left, _ := io.ReadAll(resp.Body); tt.want == nil && string(left) != held.body {
				t.Errorf("%d to %s: %q is left to pass on", held.status, tt.path, left)
			}
			_ = resp.Body.Close()
		}
		if !host.Availability.DeclinedLoadSince("big", began) {
			t.Errorf("%d: whoever expects the load has to learn that there is none", held.status)
		}
	}
}

func TestExecuteWithRetry_TooLong(t *testing.T) {
	endpoints := make([]*domain.Endpoint, 0, 4)
	for name, size := range map[string]int64{"b-small": 1000, "c-snug": 1050, "d-large": 4000, "e-unknown": 0} {
		endpoints = append(endpoints, &domain.Endpoint{Name: name, URLString: "http://" + name, ContextSize: size})
	}
	first := &domain.Endpoint{Name: "a", URLString: "http://a", ContextSize: 1000}
	refusal := &RefusalError{
		Cause: ErrTooLong, Endpoint: "a", Status: 400,
		Body: []byte(`{"error":{"prompt_tokens":900,"max_tokens":200,"limit":1000}}`),
	}
	run := func(endpoints []*domain.Endpoint) (tried []string, err error) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
		err = retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, &ports.RequestStats{},
			func(_ context.Context, _ http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
				tried = append(tried, e.Name)
				if e.Name == "a" {
					return refusal
				}
				return nil
			})
		return tried, err
	}
	if tried, err := run(append([]*domain.Endpoint{first}, endpoints...)); err != nil || strings.Join(tried, " ") != "a d-large" {
		t.Errorf("tried %v: %v", tried, err)
	}
	if tried, err := run([]*domain.Endpoint{first, {Name: "f", URLString: "http://f"}}); !errors.Is(err, ErrTooLong) || len(tried) != 1 {
		t.Errorf("tried %v: %v", tried, err)
	}
}

func TestCopyHeaders_SaguaroClient(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set(constants.HeaderXSaguaroClient, "somebody else")
	named := r.WithContext(domain.WithClient(r.Context(), &domain.Client{Name: "voice@home/" + strings.Repeat("x", 40)}))
	for _, tt := range []struct {
		r        *http.Request
		endpoint *domain.Endpoint
		want     string
	}{
		{named, &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro}, "voice-home-" + strings.Repeat("x", 21)},
		{r, &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro}, ""},
		{named, &domain.Endpoint{Name: "v", Type: "vllm"}, ""},
		{named, &domain.Endpoint{Name: "p", Type: domain.ProfileSaguaro, Peer: true}, ""},
	} {
		out := httptest.NewRequest(http.MethodPost, "/", nil)
		CopyHeaders(out, tt.r, tt.endpoint)
		if got := out.Header.Get(constants.HeaderXSaguaroClient); got != tt.want {
			t.Errorf("%s got %q, want %q", tt.endpoint.Name, got, tt.want)
		}
	}
}

func TestFitting_MeasuredBytesPerToken(t *testing.T) {
	host := func(measured float64) *domain.Endpoint {
		e := &domain.Endpoint{Name: "h", URLString: "http://h", ContextSize: 1000, Availability: domain.NewAvailability(nil, false, 0)}
		e.Availability.SetBackend(domain.BackendState{At: time.Now(), Traits: map[string]domain.ModelTraits{"m": {BytesPerToken: measured}}})
		return e
	}
	large := &domain.Endpoint{Name: "large", URLString: "http://large", ContextSize: 9000}
	body := []byte(`{"messages":[{"content":"` + strings.Repeat("some words ", 400) + `"}]}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: 4})
	for measured, want := range map[float64]int{0: 1, 4: 1, 6: 2} {
		if got := h.fitting(t.Context(), []*domain.Endpoint{host(measured), large}, "m", r, body); len(got) != want {
			t.Errorf("with %v bytes per token %d endpoints are left, want %d", measured, len(got), want)
		}
	}
}

func TestFirstData(t *testing.T) {
	const waiting = ": saguaro waiting started=false; 1 ahead\n\n"
	parts := []string{waiting, waiting + ": saguaro running\n\n", "data: {}\n\n"}
	reader, writer := io.Pipe()
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}
	started := time.Now()
	first := WatchFirstData(resp, started)
	go func() {
		for _, part := range parts {
			time.Sleep(30 * time.Millisecond)
			_, _ = io.WriteString(writer, part)
		}
		_ = writer.Close()
	}()
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != strings.Join(parts, "") {
		t.Fatalf("the comments have to pass unchanged, got %q, %v", got, err)
	}
	stats := &ports.RequestStats{FirstDataMs: 1}
	first.Note(stats)
	if stats.FirstDataMs < 80 {
		t.Errorf("first data after %d ms, but that was a comment", stats.FirstDataMs)
	}
	if WatchFirstData(&http.Response{Header: http.Header{}, Body: http.NoBody}, started) != nil {
		t.Error("only streams have comments")
	}
}

func TestOwnHeadersComeFirst(t *testing.T) {
	const sent = `{"priority":"high","mine":9,"n":1,"Rank":9}`
	names := []string{constants.HeaderXSaguaroRank, constants.HeaderXSaguaroPriority, constants.HeaderXPriorityRank, "X-Mine"}
	for _, tt := range []struct {
		name     string
		endpoint domain.Endpoint
		want     map[string]string
		body     string
	}{
		{"a known name", domain.Endpoint{Headers: map[string]string{"x-saguaro-priority": "low"}}, map[string]string{"X-Saguaro-Priority": "low"}, `{"n":1}`},
		{"at a peer", domain.Endpoint{Peer: true, Headers: map[string]string{"X-Saguaro-Rank": "1"}}, map[string]string{"X-Saguaro-Rank": "1"}, `{"n":1}`},
		{"at a Saguaro", domain.Endpoint{Type: domain.ProfileSaguaro, Headers: map[string]string{"X-Saguaro-Priority": "low"}}, map[string]string{"X-Saguaro-Priority": "low"}, `{"n":1}`},
		{"a name from the config", domain.Endpoint{Headers: map[string]string{"X-Mine": "1"}}, map[string]string{"X-Mine": "1"}, `{"n":1}`},
		{"another header", domain.Endpoint{Headers: map[string]string{"X-Team": "ours"}}, map[string]string{"X-Saguaro-Rank": "2", "X-Saguaro-Priority": "high", "X-Priority-Rank": "9", "X-Mine": "9"}, sent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.endpoint.Name, tt.endpoint.URLString = "e", "http://e"
			tt.endpoint.Availability = domain.NewAvailability(nil, false, 0)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sent))
			for name, value := range map[string]string{"X-Saguaro-Rank": "2", "X-Saguaro-Priority": "high", "X-Priority-Rank": "9", "X-Mine": "9", "X-Team": "theirs"} {
				r.Header.Set(name, value)
			}
			r.Header["X_mine"], r.Header["X_team"] = []string{"9"}, []string{"theirs"}
			ctx := constants.WithRequestRank(r.Context(), domain.RequestRank{Rank: 2, Claimed: true, Headers: []string{"X-Mine"}, Fields: []string{"mine"}})
			r = r.WithContext(ctx)
			out := httptest.NewRequest(http.MethodPost, "/", nil)
			CopyHeaders(out, r, &tt.endpoint)
			for _, name := range names {
				if got := out.Header.Get(name); got != tt.want[name] {
					t.Errorf("%s: %q, want %q", name, got, tt.want[name])
				}
			}
			for own, value := range tt.endpoint.Headers {
				variant := strings.ReplaceAll(http.CanonicalHeaderKey(own), "-", "_")
				if got := out.Header.Values(own); len(got) != 1 || got[0] != value {
					t.Errorf("%s: %q", own, got)
				}
				for name := range out.Header {
					if strings.EqualFold(name, variant) {
						t.Errorf("%s was kept", name)
					}
				}
			}
			RewriteModelForAlias(ctx, r, &tt.endpoint)
			if body, _ := io.ReadAll(r.Body); string(body) != tt.body {
				t.Errorf("body %s, want %s", body, tt.body)
			}
		})
	}
}

func TestSaguaro_GetsTheRankOnce(t *testing.T) {
	saguaro := func(span ...int) *domain.Endpoint {
		e := &domain.Endpoint{Name: "s", URLString: "http://s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
		e.Availability.SetBackend(domain.BackendState{At: time.Now(), PriorityRange: span})
		return e
	}
	const (
		sent    = `{ "priority":"high", "messages":[ {"priority":1} ],"Rank":9,"n":1,"RANK":8 }`
		cleaned = `{ "messages":[ {"priority":1} ],"n":1 }`
	)
	for _, tt := range []struct {
		name           string
		endpoint       *domain.Endpoint
		rank           domain.RequestRank
		wantRank, high string
		body           string
	}{
		{"new", saguaro(0, 9), domain.RequestRank{Rank: 9, Claimed: true}, "9", "", cleaned},
		{"0 is never sent", saguaro(0, 9), domain.RequestRank{Claimed: true}, "1", "", cleaned},
		{"only the default", saguaro(0, 9), domain.RequestRank{Rank: 5}, "", "", cleaned},
		{"old, urgent", saguaro(), domain.RequestRank{Rank: 8, Claimed: true}, "8", "high", cleaned},
		{"old", saguaro(), domain.RequestRank{Rank: 7, Claimed: true}, "7", "", cleaned},
		{"another backend", &domain.Endpoint{Name: "v", URLString: "http://v", Type: "vllm"}, domain.RequestRank{Rank: 3, Claimed: true}, "7", "high", sent},
		{"peer", &domain.Endpoint{Name: "p", URLString: "http://p", Peer: true}, domain.RequestRank{Rank: 3, Claimed: true}, "3", "", cleaned},
		{"peer, only the default", &domain.Endpoint{Name: "p", URLString: "http://p", Peer: true}, domain.RequestRank{Rank: 5}, "7", "high", sent},
		{"peer, by the task", &domain.Endpoint{Name: "p", URLString: "http://p", Peer: true}, domain.RequestRank{Rank: 8, Claimed: true, ByTask: true}, "8", "", cleaned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(sent))
			r.Header.Set(constants.HeaderXSaguaroPriority, "high")
			r.Header.Set(constants.HeaderXSaguaroRank, "7")
			r.Header["X_saguaro_rank"] = []string{"9"}
			ctx := constants.WithRequestRank(r.Context(), tt.rank)
			r = r.WithContext(ctx)
			out := httptest.NewRequest(http.MethodPost, "/", nil)
			CopyHeaders(out, r, tt.endpoint)
			if rank, high := out.Header.Get(constants.HeaderXSaguaroRank), out.Header.Get(constants.HeaderXSaguaroPriority); rank != tt.wantRank || high != tt.high {
				t.Errorf("rank %q, priority %q, want %q and %q", rank, high, tt.wantRank, tt.high)
			}
			if _, kept := out.Header["X_saguaro_rank"]; kept != (tt.body == sent) {
				t.Errorf("underscore variant kept: %v", kept)
			}
			RewriteModelForAlias(ctx, r, tt.endpoint)
			if body, _ := io.ReadAll(r.Body); string(body) != tt.body || r.ContentLength != int64(len(tt.body)) {
				t.Errorf("body %s", body)
			}
		})
	}
	for body, want := range map[string]string{
		`{"rank":1}`: `{}`, `{"m":1}`: `{"m":1}`, `[1]`: `[1]`, ``: ``, `{"rank":1,`: `{"rank":1,`, `{"priority":{"a":[1]},"m":"rank"}`: `{"m":"rank"}`,
	} {
		if got := string(WithoutRank([]byte(body))); got != want {
			t.Errorf("%s became %s, want %s", body, got, want)
		}
	}
}

// No room on the card for a conversation is no load of the model: the host has it already, so
// nothing of it may be expected, remembered or waited for. When the host's report is older than
// backendMaxAge the installed list's own Loaded word says the same, so a load is expected only
// where that word does not say the model is loaded.
func TestNoteLoad_NoRoomOnTheCard(t *testing.T) {
	for _, tt := range []struct {
		name    string
		age     time.Duration
		loaded  bool
		swaps   bool
		paused  bool
		decline bool
	}{
		{name: "the host says it has the model", age: 0, loaded: true},
		// The installed list is the only word left when the report is too old, and it says
		// the model is loaded, so the refusal is not taken for a load. Before, an old report
		// made the host pause for up to 5 minutes for a refusal that says nothing loads.
		{name: "its report is too old, but its list says it has the model", age: 11 * time.Second, loaded: true},
		{name: "its report is too old and its list says the model is not loaded", age: 11 * time.Second, swaps: true, paused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := &domain.Endpoint{Name: "s", URLString: "http://s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
			host.Availability.SetInstalled([]domain.InstalledModel{{Name: "m", Loaded: tt.loaded}})
			host.Availability.SetBackend(domain.BackendState{At: time.Now().Add(-tt.age), Loaded: []string{"m"}})
			noteLoad(t.Context(), host, "m", &RefusalError{Cause: ErrUnavailable})
			if got := host.Availability.Swapping(); got != tt.swaps {
				t.Errorf("a load is expected: %v, want %v", got, tt.swaps)
			}
			if got := host.Availability.Paused() != ""; got != tt.paused {
				t.Errorf("paused %q, want a pause %v", host.Availability.Paused(), tt.paused)
			}
			if host.Availability.DeclinedLoadSince("m", time.Now().Add(-time.Minute)) {
				t.Error("a refusal that is no load is no refusal to load")
			}
		})
	}
}

// Whoever refuses to load a model must not be thought to load it.
func TestNoteLoad(t *testing.T) {
	for _, tt := range []struct {
		err               error
		expects, declines bool
	}{{ErrUnavailable, true, false}, {ErrCardsHeld, false, true}, {ErrNoSuchModel, false, true}, {ErrWontSwitch, false, true}, {ErrNotStarted, false, false}} {
		host := &domain.Endpoint{Name: "s", URLString: "http://s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
		host.Availability.SetInstalled([]domain.InstalledModel{{Name: "m"}})
		noteLoad(t.Context(), host, "m", &RefusalError{Cause: tt.err})
		if got := host.Availability.Swapping(); got != tt.expects {
			t.Errorf("%v: expects a load: %v", tt.err, got)
		}
		if got := host.Availability.DeclinedLoadSince("m", time.Now().Add(-time.Minute)); got != tt.declines {
			t.Errorf("%v: declined: %v", tt.err, got)
		}
		if !host.Availability.MayLoad("m") {
			t.Errorf("%v: the next request may ask for it again", tt.err)
		}
	}
}
