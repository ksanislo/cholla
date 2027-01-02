package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

const (
	// stickySource is the key source of the tests: a chat is known by its key alone.
	stickySource = "session_header"
	// the body of an error of a real backend, whose message a chat's failure log is to carry.
	errorBody = `{"error":{"message":"non-finite logits","type":"server_error"}}`
)

// firstHost always takes the first endpoint it is given, so a test says where a chat goes by
// the order of the list the selector is handed.
type firstHost struct{}

func (firstHost) Select(_ context.Context, endpoints []*domain.Endpoint) (*domain.Endpoint, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("no endpoints available")
	}
	return endpoints[0], nil
}

func (firstHost) Name() string { return "first" }

func (firstHost) IncrementConnections(*domain.Endpoint) {}

func (firstHost) DecrementConnections(*domain.Endpoint) {}

// answering is a backend that answers as answer says, once per request that reaches it.
func answering(t *testing.T, answer func(hit int32, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		answer(hit, w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// plainAnswer answers every request with the same status and body.
func plainAnswer(status int, body string) func(int32, http.ResponseWriter, *http.Request) {
	return func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// streamAnswer sends the events of one stream, each of them as it comes.
func streamAnswer(events ...string) func(int32, http.ResponseWriter, *http.Request) {
	return func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, event := range events {
			_, _ = io.WriteString(w, "data: "+event+"\n\n")
			if flush, ok := w.(http.Flusher); ok {
				flush.Flush()
			}
		}
	}
}

// saguaroHost is a host that answers refusals in its own format.
func saguaroHost(name, url string) *domain.Endpoint {
	endpoint := chatHost(name, url)
	endpoint.Type = domain.ProfileSaguaro
	return endpoint
}

// chatHost is a host of the kind the engines talk to most often.
func chatHost(name, url string) *domain.Endpoint {
	endpoint := createTestEndpoint(name, url, domain.StatusHealthy)
	endpoint.Availability = domain.NewAvailability(nil, false, 0)
	return endpoint
}

// failingHostProxy builds one of the engines over a real sticky session wrapper, so that a
// chat is pinned by its key and a failure of its host is noted for it.
func failingHostProxy(t *testing.T, engine string, endpoints []*domain.Endpoint) ports.ProxyService {
	t.Helper()
	sticky := balancer.NewStickySessionWrapper(firstHost{}, config.StickySessionConfig{
		KeySources:     []string{stickySource},
		MaxSessions:    64,
		IdleTTLSeconds: 3600,
		Enabled:        true,
	})
	sticky.Start()
	t.Cleanup(sticky.Stop)
	svc, err := NewFactory(createTestStatsCollector(), nil, createTestLogger()).
		Create(engine, &mockDiscoveryService{endpoints: endpoints}, sticky, &Configuration{})
	require.NoError(t, err)
	return svc
}

// chatTurn sends one turn of the chat named by key, and returns what the client was answered.
func chatTurn(t *testing.T, svc ports.ProxyService, endpoints []*domain.Endpoint, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req, stats, rlog := createTestRequestWithBody(http.MethodPost, "/v1/chat/completions", body)
	req = req.WithContext(chatContext(req.Context(), key))
	w := httptest.NewRecorder()
	require.NoError(t, svc.ProxyRequestToEndpoints(req.Context(), w, req, endpoints, stats, rlog))
	return w
}

// chatContext is what the HTTP handlers give a request: the chat it belongs to, and the
// progress that follows the answer of each attempt.
func chatContext(ctx context.Context, key string) context.Context {
	ctx = constants.WithStickyAffinity(ctx, domain.StickyAffinity{Key: key, Source: stickySource})
	return domain.WithRequestProgress(ctx, domain.NewRequestProgress(domain.RequestAbout{Model: "m"}))
}

// answeredBy is the name of the host that answered, from the header the engines set.
func answeredBy(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	name := w.Header().Get("X-Olla-Endpoint")
	require.NotEmpty(t, name, "the answer says which host gave it")
	return name
}

// A chat leaves a host that answers it with a 5xx, and stays with one whose answer was about
// the request or about the client. Every case ends with a 5xx that does move the chat, so
// that none of them can pass with the rule left out.
func TestFailingHost_BothEngines(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		endpoint func(name, url string) *domain.Endpoint
		answer   func(int32, http.ResponseWriter, *http.Request)
		status   int
		moves    bool
	}{
		{
			name:   "a 500 with an error body",
			answer: plainAnswer(http.StatusInternalServerError, errorBody),
			status: http.StatusInternalServerError,
			moves:  true,
		},
		{
			name:   "a 503 that says nothing of a refusal",
			answer: plainAnswer(http.StatusServiceUnavailable, `{"error":{"message":"overloaded"}}`),
			status: http.StatusServiceUnavailable,
			moves:  true,
		},
		{
			name:   "an error event as the first thing in a stream",
			answer: streamAnswer(`{"type":"error","error":{"message":"non-finite logits"}}`),
			status: http.StatusOK,
			moves:  true,
		},
		{
			name: "an error event once the answer's text has gone",
			answer: streamAnswer(
				`{"choices":[{"delta":{"content":"hello"}}]}`,
				`{"type":"error","error":{"message":"stream cut"}}`,
			),
			status: http.StatusOK,
			moves:  false,
		},
		{
			// Rule 4: the request may have brought the engine down, so it must not be led to
			// another host by Cholla.
			name:     "an engine crash the host says so about",
			endpoint: saguaroHost,
			answer: func(_ int32, w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"engine_crashed","message":"engine stopped unexpectedly","retryable":true}}`)
			},
			status: http.StatusServiceUnavailable,
			moves:  false,
		},
		{
			name:   "a 400 about the request",
			answer: plainAnswer(http.StatusBadRequest, `{"error":{"message":"context length exceeded"}}`),
			status: http.StatusBadRequest,
			moves:  false,
		},
		{
			name:   "a 404 for a model the host has not",
			answer: plainAnswer(http.StatusNotFound, `{"error":{"message":"model not found"}}`),
			status: http.StatusNotFound,
			moves:  false,
		},
	} {
		for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				host := tc.endpoint
				if host == nil {
					host = chatHost
				}
				failing, hitsA := answering(t, tc.answer)
				other, hitsB := answering(t, plainAnswer(http.StatusOK, "from-b"))
				endpoints := []*domain.Endpoint{host("a", failing.URL), host("b", other.URL)}
				svc := failingHostProxy(t, engine, endpoints)

				first := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
				require.Equal(t, int32(1), hitsA.Load(), "the chat reached its host")
				require.Equal(t, tc.status, first.Code, "the host's own answer goes to the client")

				second := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
				if tc.moves {
					require.Equal(t, int32(1), hitsB.Load(), "the next turn asks another host")
					assert.Equal(t, "b", answeredBy(t, second))
				} else {
					assert.Equal(t, int32(0), hitsB.Load(), "no other host was asked")
					assert.Equal(t, "a", answeredBy(t, second))
				}

				// None of the above means anything unless a 5xx does move a chat, so the
				// same is shown here for a chat of its own.
				unwell, hitsC := answering(t, plainAnswer(http.StatusInternalServerError, errorBody))
				well, hitsD := answering(t, plainAnswer(http.StatusOK, "from-d"))
				fleet := []*domain.Endpoint{chatHost("c", unwell.URL), chatHost("d", well.URL)}
				chatTurn(t, svc, fleet, "another chat", `{"model":"m"}`)
				last := chatTurn(t, svc, fleet, "another chat", `{"model":"m"}`)
				require.Equal(t, int32(1), hitsC.Load(), "that chat reached the host that fails it")
				require.Equal(t, int32(1), hitsD.Load(), "and left it for another")
				assert.Equal(t, "d", answeredBy(t, last))
			})
		}
	}
}

// A failure of a chat only says something about that chat: another gateway is not left out as
// a whole for one of its hosts, and a chat alone is still served by the only host there is.
func TestFailingHostPeersAndAlone_BothEngines(t *testing.T) {
	t.Parallel()

	for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
		t.Run(engine+"/a linked gateway is not left out as a whole", func(t *testing.T) {
			t.Parallel()
			gateway, hits := answering(t, plainAnswer(http.StatusInternalServerError, errorBody))
			other, _ := answering(t, plainAnswer(http.StatusOK, "from-b"))
			peer := chatHost("gateway", gateway.URL)
			peer.Peer = true
			endpoints := []*domain.Endpoint{peer, chatHost("b", other.URL)}
			svc := failingHostProxy(t, engine, endpoints)

			chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
			second := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
			assert.Equal(t, int32(2), hits.Load(), "the gateway is asked again, for the hosts behind it are still there")
			assert.Equal(t, "gateway", answeredBy(t, second))
			assertFailureMovesAChat(t, svc)
		})

		t.Run(engine+"/the only host serves the chat", func(t *testing.T) {
			t.Parallel()
			only, hits := answering(t, plainAnswer(http.StatusInternalServerError, errorBody))
			endpoints := []*domain.Endpoint{chatHost("a", only.URL)}
			svc := failingHostProxy(t, engine, endpoints)

			first := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
			second := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
			assert.Equal(t, int32(2), hits.Load(), "the only host answers both turns")
			assert.Equal(t, http.StatusInternalServerError, first.Code)
			assert.Equal(t, http.StatusInternalServerError, second.Code)
			assert.Equal(t, "a", answeredBy(t, second))
			assertFailureMovesAChat(t, svc)
		})
	}
}

// A client that walks away mid-answer has not been failed by its host.
func TestFailingHostClientGone_BothEngines(t *testing.T) {
	t.Parallel()

	for _, engine := range []string{DefaultProxySherpa, DefaultProxyOlla} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			begun, release := make(chan struct{}), make(chan struct{})
			var hits atomic.Int32
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if hits.Add(1) > 1 {
					// Only the turn whose client went away is left hanging.
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, "from-a")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n")
				if flush, ok := w.(http.Flusher); ok {
					flush.Flush()
				}
				close(begun)
				<-release
			}))
			t.Cleanup(slow.Close)
			other, _ := answering(t, plainAnswer(http.StatusOK, "from-b"))
			endpoints := []*domain.Endpoint{chatHost("a", slow.URL), chatHost("b", other.URL)}
			svc := failingHostProxy(t, engine, endpoints)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, stats, rlog := createTestRequestWithBody(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`)
			req = req.WithContext(chatContext(ctx, "chat"))
			over := make(chan error, 1)
			go func() {
				over <- svc.ProxyRequestToEndpoints(req.Context(), httptest.NewRecorder(), req, endpoints, stats, rlog)
			}()
			<-begun
			cancel() // the client goes away in the middle of the answer
			close(release)
			_ = <-over

			second := chatTurn(t, svc, endpoints, "chat", `{"model":"m"}`)
			assert.Equal(t, int32(2), hits.Load(), "the next turn goes back to the host that was answering it")
			assert.Equal(t, "a", answeredBy(t, second))
			assertFailureMovesAChat(t, svc)
		})
	}
}

// assertFailureMovesAChat shows that a 5xx does move a chat of its own, so that a case above
// which says the chat stays cannot pass with the rule left out.
func assertFailureMovesAChat(t *testing.T, svc ports.ProxyService) {
	t.Helper()
	unwell, hits := answering(t, plainAnswer(http.StatusInternalServerError, errorBody))
	well, others := answering(t, plainAnswer(http.StatusOK, "from-d"))
	fleet := []*domain.Endpoint{chatHost("c", unwell.URL), chatHost("d", well.URL)}
	chatTurn(t, svc, fleet, "another chat", `{"model":"m"}`)
	last := chatTurn(t, svc, fleet, "another chat", `{"model":"m"}`)
	require.Equal(t, int32(1), hits.Load(), "that chat reached the host that fails it")
	require.Equal(t, int32(1), others.Load(), "and left it for another")
	assert.Equal(t, "d", answeredBy(t, last))
}
