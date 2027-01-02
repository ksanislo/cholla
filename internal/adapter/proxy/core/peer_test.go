package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

func TestIsPeerUnserved(t *testing.T) {
	for _, tt := range []struct {
		name   string
		peer   bool
		mark   string
		status int
		want   bool
	}{
		{"marked by a peer", true, "true", http.StatusServiceUnavailable, true},
		{"unmarked may have run", true, "", http.StatusBadGateway, false},
		{"an ordinary host cannot mark", false, "true", http.StatusBadGateway, false},
		{"success", true, "true", http.StatusOK, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tt.status, Header: http.Header{}}
			resp.Header.Set(constants.HeaderXOllaUnserved, tt.mark)
			if got := IsPeerUnserved(resp, &domain.Endpoint{Peer: tt.peer}); got != tt.want {
				t.Errorf("got %t", got)
			}
		})
	}
}

func TestExecuteWithRetry_PeerUnserved(t *testing.T) {
	unserved := fmt.Errorf("%w: peer answered 503", ErrPeerUnserved)
	refused := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	reset := &net.OpError{Op: "read", Err: errors.New("connection reset")}
	tests := []struct {
		name          string
		errs          []error // by attempt
		wantCalls     int
		wantAttempted bool
		wantErr       error
	}{
		{"retried elsewhere", []error{unserved, nil}, 2, true, nil},
		{"every endpoint refused", []error{unserved, unserved}, 2, false, ErrPeerUnserved},
		{"never connected", []error{refused, common.ErrDialTimeout}, 2, false, common.ErrDialTimeout},
		{"one may have run", []error{reset, unserved}, 2, true, ErrPeerUnserved},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoints := []*domain.Endpoint{
				{Name: "p", Peer: true, Status: domain.StatusHealthy, URLString: "http://p"},
				{Name: "h", Status: domain.StatusHealthy, URLString: "http://h"},
			}
			disc := &testDiscoveryService{}
			h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			calls := 0
			stats := &ports.RequestStats{}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
			err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, stats,
				func(_ context.Context, _ http.ResponseWriter, r *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					if body, _ := io.ReadAll(r.Body); string(body) != "body" {
						t.Errorf("attempt %d got body %q", calls, body)
					}
					calls++
					return tt.errs[calls-1]
				})
			if calls != tt.wantCalls || stats.Attempted != tt.wantAttempted || !errors.Is(err, tt.wantErr) {
				t.Errorf("calls %d, attempted %t, err %v", calls, stats.Attempted, err)
			}
		})
	}
}

func TestExecuteWithRetry_PeerRefusalIsPassedOn(t *testing.T) {
	refusal := func(name string, status int) error { return &RefusalError{Endpoint: name, Status: status} }
	refused := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	reset := &net.OpError{Op: "read", Err: errors.New("connection reset")}
	for _, tt := range []struct {
		name          string
		idempotent    string
		tries         int // of the transport, for each attempt
		errs          []error
		want          int // the refusal's status, 0 for none
		wantAttempted bool
	}{
		{"over a host that is down", "", 1, []error{refusal("p", 429), refused}, 429, false},
		{"a limit over an unknown model", "", 1, []error{refusal("p", 429), refusal("q", 404)}, 429, false},
		{"the last one otherwise", "", 1, []error{refusal("p", 404), refusal("q", 503)}, 503, false},
		{"not over one that may have run", "", 1, []error{refusal("p", 429), reset}, 0, true},
		{"the transport may have resent it", "Idempotency-Key", 2, []error{refused, refused}, 0, true},
		{"but did not", "Idempotency-Key", 1, []error{refusal("p", 429), refused}, 429, false},
		{"with either header", "X-Idempotency-Key", 2, []error{refusal("p", 429), refused}, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoints := []*domain.Endpoint{{Name: "p", Peer: true, URLString: "http://p"}, {Name: "h", URLString: "http://h"}}
			h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			stats, calls := &ports.RequestStats{}, 0
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
			if tt.idempotent != "" {
				r.Header.Set(tt.idempotent, "k")
			}
			err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, endpoints, &firstSelector{}, stats,
				func(ctx context.Context, _ http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					calls++
					if trace := httptrace.ContextClientTrace(ctx); trace != nil {
						for range tt.tries {
							trace.GetConn("host:80")
						}
					}
					return tt.errs[calls-1]
				})
			got := 0
			if refusal, ok := errors.AsType[*RefusalError](err); ok {
				got = refusal.Status
			}
			if calls != 2 || got != tt.want || stats.Attempted != tt.wantAttempted {
				t.Errorf("calls %d, status %d, attempted %t: %v", calls, got, stats.Attempted, err)
			}
		})
	}
}

func TestNewPeerRefusal(t *testing.T) {
	for size, want := range map[int]int{5: 5, maxRefusalBody: maxRefusalBody, maxRefusalBody + 1: 0} {
		resp := &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", size)))}
		got := NewPeerRefusal(resp, &domain.Endpoint{Name: "p"})
		if len(got.Body) != want || !errors.Is(got, ErrPeerUnserved) || got.Error() != "peer has no endpoint for the request: p answered 429" {
			t.Errorf("size %d: got %d bytes, %v", size, len(got.Body), got)
		}
	}
}

type firstSelector struct{}

func (*firstSelector) Select(_ context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	return endpoints[0], nil
}
func (*firstSelector) Name() string                          { return "first" }
func (*firstSelector) IncrementConnections(*domain.Endpoint) {}
func (*firstSelector) DecrementConnections(*domain.Endpoint) {}
