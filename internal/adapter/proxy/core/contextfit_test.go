package core

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

func TestFitting(t *testing.T) {
	const perToken = 4
	text := func(tokens int) string { return strings.Repeat("some words ", tokens*perToken/11) }
	chat := func(content, more string) string {
		return `{"model":"m","messages":[{"role":"user","content":"` + content + `"}]` + more + `}`
	}
	tests := []struct {
		name, body, path string
		want             string
	}{
		{name: "short", body: chat("hi", ""), want: "small large reported unknown"},
		{name: "too long for one", body: chat(text(1500), ""), want: "large reported unknown"},
		{name: "the answer has to fit too", body: chat("hi", `,"max_tokens":1500`), want: "large reported unknown"},
		{name: "the smaller of two limits counts", body: chat(text(5000), ""), want: "large unknown"},
		{name: "an image is not text", body: chat("data:image/png;base64,"+strings.Repeat("iVBORw0KGgo", 4000), `,"max_tokens":500`), want: "large reported unknown"},
		{name: "tool definitions count", body: chat("hi", `,"tools":[{"description":"`+text(1500)+`"}]`), want: "large reported unknown"},
		{name: "embeddings are cut into pieces", path: "/v1/embeddings", body: chat(text(1500), ""), want: "small large reported unknown"},
	}
	endpoints := []*domain.Endpoint{
		{Name: "small", ContextSize: 1000}, {Name: "large", ContextSize: 100000},
		{Name: "reported", ContextSize: 4000, Availability: domain.NewAvailability(nil, false, 0)}, {Name: "unknown"},
	}
	endpoints[2].Availability.SetBackend(domain.BackendState{At: time.Now(), Contexts: map[string]int64{"m": 9000}})
	names := func(endpoints []*domain.Endpoint) string {
		var all []string
		for _, endpoint := range endpoints {
			all = append(all, endpoint.Name)
		}
		return strings.Join(all, " ")
	}
	h := retryHandlerWith(proxyconfig.RetryPolicy{ContextBytesPerToken: perToken})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.path == "" {
				tt.path = "/v1/chat/completions"
			}
			r := httptest.NewRequest(http.MethodPost, tt.path, nil)
			if got := names(h.fitting(t.Context(), endpoints, "m", r, []byte(tt.body))); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
			if got := retryHandlerWith(proxyconfig.RetryPolicy{}).fitting(t.Context(), endpoints, "m", r, []byte(tt.body)); len(got) != 4 {
				t.Errorf("off by default, got %s", names(got))
			}
		})
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if got := names(h.fitting(t.Context(), endpoints[:3], "m", r, []byte(chat(text(200000), "")))); got != "large" {
		t.Errorf("the largest gets to say that it is too long, got %s", got)
	}
}

// gateKeeper admits to the first endpoint that has not declined.
type gateKeeper struct {
	firstSelector
	released int
	refused  int
	waits    bool
}

func (g *gateKeeper) Queues() bool { return g.waits }

func (*gateKeeper) Leave(*domain.Ticket) {}

func (g *gateKeeper) Admit(_ context.Context, ticket *domain.Ticket, endpoints []*domain.Endpoint) (*domain.Place, error) {
	for _, endpoint := range endpoints {
		if !ticket.Declined(endpoint.URLString, time.Now()) {
			place := domain.NewPlace(endpoint, func() { g.released++ })
			place.OnRefusal(func() { g.refused++ })
			return place, nil
		}
	}
	return nil, &domain.AdmissionError{Status: 503, Reason: "full"}
}

func TestExecuteWithRetry_Places(t *testing.T) {
	refusal := &RefusalError{Cause: ErrUnavailable, Endpoint: "a", Status: 503, Header: http.Header{headerRetryAfter: {"5"}}}
	for _, tt := range []struct {
		name     string
		first    func() error
		released int
		calls    int
		refused  int
	}{
		{"success", func() error { return nil }, 1, 1, 0},
		{"error", func() error { return errors.New("broken") }, 1, 1, 1},
		{"declined, then elsewhere", func() error { return refusal }, 2, 2, 1},
		{"panic", func() error { panic(http.ErrAbortHandler) }, 1, 1, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gate, calls := &gateKeeper{waits: true}, 0
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
			func() {
				defer func() { _ = recover() }()
				_ = retryHandlerWith(proxyconfig.RetryPolicy{Disabled: true}).ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r,
					[]*domain.Endpoint{{Name: "a", URLString: "http://a"}, {Name: "b", URLString: "http://b"}}, gate, &ports.RequestStats{},
					func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
						calls++
						if calls > 1 {
							return nil
						}
						return tt.first()
					})
			}()
			if gate.released != tt.released || gate.refused != tt.refused || calls != tt.calls {
				t.Errorf("%d places released, %d refused after %d calls", gate.released, gate.refused, calls)
			}
		})
	}
}

func TestAnswersWhole(t *testing.T) {
	for _, tt := range []struct {
		path, body string
		want       bool
	}{
		{"/v1/chat/completions", `{"stream":true}`, false},
		{"/v1/chat/completions", `{"stream":false}`, true},
		{"/v1/chat/completions", `{"messages":[{"stream":true}]}`, true},
		{"/v1/messages", ``, true},
		{"/api/chat", `{}`, false},
		{"/api/generate/", `{"stream":null}`, false},
		{"/api/chat", `{"stream":false}`, true},
		{"/api/v1/chat", `{}`, true},
	} {
		if got := answersWhole(tt.path, []byte(tt.body)); got != tt.want {
			t.Errorf("%s %s: %t", tt.path, tt.body, got)
		}
	}
}
