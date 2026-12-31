package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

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
		{name: "does not say", status: 503, retryAfter: "5", body: `{"error":{}}`, want: ErrUnavailable},
		{name: "does not say, 500", status: 500, body: `{"error":{}}`},
		{name: "the client's own deadline", status: 503, body: `{"error":{"code":"wait_expired","started":false}}`},
		{name: "too long", status: 400, body: tooLong, want: ErrTooLong},
		{name: "another 400", status: 400, body: `{"error":{"code":"bad"}}`},
		{name: "no such model", status: 404, body: `{"error":{"code":"model_not_found"}}`, want: ErrNoSuchModel},
		{name: "another 404", status: 404, body: `not found`},
		{name: "a page", status: 500, body: strings.Repeat("x", maxRefusalBody+1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := &domain.Endpoint{Name: "s", Type: domain.ProfileSaguaro, Availability: domain.NewAvailability(nil, false, 0)}
			resp := answer(tt.status, tt.retryAfter, tt.body)
			defer func() { _ = resp.Body.Close() }()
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
