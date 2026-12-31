package core

import (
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

func retryHandlerWith(policy proxyconfig.RetryPolicy) *RetryHandler {
	return NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)), WithRetryPolicy(policy))
}

func answer(status int, retryAfter, body string) *http.Response {
	resp := &http.Response{StatusCode: status, Header: http.Header{"X-Host-Key": {"secret"}}, Body: io.NopCloser(strings.NewReader(body))}
	if retryAfter != "" {
		resp.Header.Set(headerRetryAfter, retryAfter)
	}
	return resp
}

func TestDeclined(t *testing.T) {
	host, peer := &domain.Endpoint{Name: "h", AuthHeaderName: "X-Host-Key"}, &domain.Endpoint{Name: "p", Peer: true}
	const loading = `{"error":{"message":"loading","code":"model_loading"}}`
	tests := []struct {
		name       string
		retryAfter string
		body       string
		endpoint   *domain.Endpoint
		policy     proxyconfig.RetryPolicy
		status     int
		want       bool
	}{
		{name: "not now", status: 503, retryAfter: "5", body: loading, endpoint: host, want: true},
		{name: "no memory for the context", status: 503, retryAfter: "5", body: `{"error":{"message":"no VRAM is left for 131072 tokens of context","code":"model_loading","saguaro_code":"ERR-7"}}`, endpoint: host, want: true},
		{name: "even if POSTs are not replayed", status: 503, retryAfter: "5", body: loading, endpoint: host, policy: proxyconfig.RetryPolicy{NoNonIdempotent: true}, want: true},
		{name: "no Retry-After", status: 503, retryAfter: "", body: loading, endpoint: host},
		{name: "another 5xx", status: 502, retryAfter: "5", body: loading, endpoint: host},
		{name: "a limit is for the client", status: 429, retryAfter: "5", body: loading, endpoint: host},
		{name: "retry is off", status: 503, retryAfter: "5", body: loading, endpoint: host, policy: proxyconfig.RetryPolicy{Disabled: true}},
		{name: "a peer that did not mark it", status: 503, retryAfter: "5", body: loading, endpoint: peer},
		{name: "the client's own deadline", status: 503, retryAfter: "5", body: `{"error":{"code":"wait_expired"}}`, endpoint: host},
		{name: "the same by number", status: 503, retryAfter: "5", body: `{"error":{"saguaro_code":"ERR-10"}}`, endpoint: host},
		{name: "a crash, by its code", status: 503, retryAfter: "5", body: `{"error":{"code":"engine_crashed","message":"the engine ended"}}`, endpoint: host},
		{name: "a crash", status: 503, retryAfter: "5", body: `{"error":{"message":"the engine stopped unexpectedly (exit code 1); the next request restarts it"}}`, endpoint: host},
		{name: "no error message", status: 503, retryAfter: "5", body: strings.Repeat("x", maxRefusalBody+1), endpoint: host},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := answer(tt.status, tt.retryAfter, tt.body)
			defer func() { _ = resp.Body.Close() }()
			err := retryHandlerWith(tt.policy).Declined(resp, tt.endpoint)
			if (err != nil) != tt.want {
				t.Fatalf("got %v", err)
			}
			if err == nil {
				if left, _ := io.ReadAll(resp.Body); string(left) != tt.body {
					t.Errorf("%d of %d bytes left to relay", len(left), len(tt.body))
				}
				return
			}
			refusal, ok := errors.AsType[*RefusalError](err)
			if !ok || !errors.Is(err, ErrUnavailable) || string(refusal.Body) != tt.body ||
				refusal.Header.Get(headerRetryAfter) != "5" || refusal.Header.Get("X-Host-Key") != "" {
				t.Errorf("got %+v", err)
			}
		})
	}
}

func TestExecuteWithRetry_Declined(t *testing.T) {
	declined := func(name string) error {
		return &RefusalError{Cause: ErrUnavailable, Endpoint: name, Status: 503, Header: http.Header{headerRetryAfter: {"0"}}}
	}
	tests := []struct {
		name    string
		policy  proxyconfig.RetryPolicy
		refuses int // how many attempts are declined before one succeeds
		calls   int
		ok      bool
	}{
		{"another host takes it", proxyconfig.RetryPolicy{}, 1, 2, true},
		{"nobody does", proxyconfig.RetryPolicy{}, 9, 2, false},
		{"one does after a wait", proxyconfig.RetryPolicy{UnavailableWait: 5 * time.Second}, 2, 3, true},
		{"the wait is bounded", proxyconfig.RetryPolicy{UnavailableWait: 300 * time.Millisecond}, 9, 4, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			endpoints := []*domain.Endpoint{{Name: "a", URLString: "http://a"}, {Name: "b", URLString: "http://b"}}
			stats, calls := &ports.RequestStats{}, 0
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
			err := retryHandlerWith(tt.policy).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, stats,
				func(_ context.Context, _ http.ResponseWriter, r *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
					if body, _ := io.ReadAll(r.Body); string(body) != "body" {
						t.Errorf("attempt %d got body %q", calls, body)
					}
					calls++
					if calls > tt.refuses {
						return nil
					}
					return declined(e.Name)
				})
			if calls != tt.calls || (err == nil) != tt.ok || stats.Attempted != tt.ok {
				t.Errorf("calls %d, attempted %t, err %v", calls, stats.Attempted, err)
			}
			if _, exhausted := errors.AsType[*ExhaustedError](err); !tt.ok && !exhausted {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestExecuteWithRetry_HoldAppearsDuringTheFirstAttempt(t *testing.T) {
	held := false
	b := &domain.Endpoint{Name: "b", URLString: "http://b", Availability: domain.NewAvailability(func() []domain.Hold {
		if held {
			return []domain.Hold{{}}
		}
		return nil
	}, false, 0)}
	h, calls := retryHandlerWith(proxyconfig.RetryPolicy{}), 0
	run := func(endpoints ...*domain.Endpoint) error {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
		return h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, &ports.RequestStats{},
			func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
				calls++
				held = true
				time.Sleep(600 * time.Millisecond) // a hold is noticed within half a second
				return &RefusalError{Cause: ErrUnavailable, Endpoint: "a", Status: 503, Header: http.Header{}}
			})
	}
	if err := run(&domain.Endpoint{Name: "a", URLString: "http://a"}, b); calls != 1 || !errors.Is(err, ErrUnavailable) {
		t.Errorf("%d calls, %v", calls, err)
	}
	if err := run(b); calls != 1 || !errors.Is(err, ErrEndpointsPaused) {
		t.Errorf("only a held host: %d calls, %v", calls, err)
	}
}

func TestExecuteWithRetry_OnlyWhenLoadedPicksTheLoadedModel(t *testing.T) {
	desktop := &domain.Endpoint{Name: "d", URLString: "http://d", Availability: domain.NewAvailability(nil, true, 10*time.Minute)}
	desktop.Availability.SetBackend(domain.BackendState{At: time.Now(), Loaded: []string{"small"}})
	desktop.Availability.NoteActive(time.Now().Add(-8 * time.Minute))
	choice := domain.NewModelChoice(map[string][]string{"http://d": {"big", "small"}}, nil)
	ctx := constants.WithModelChoice(t.Context(), choice)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	asked := ""
	err := retryHandlerWith(proxyconfig.RetryPolicy{}).ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{desktop},
		&firstSelector{}, &ports.RequestStats{Model: "alias"},
		func(ctx context.Context, w http.ResponseWriter, _ *http.Request, e *domain.Endpoint, _ *ports.RequestStats) error {
			asked, _ = constants.GetEndpointModel(ctx, e.URLString)
			w.WriteHeader(http.StatusOK)
			return nil
		})
	if err != nil || asked != "small" {
		t.Errorf("asked for %q, %v", asked, err)
	}
}
