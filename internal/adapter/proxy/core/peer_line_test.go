package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

func TestCopyHeaders_PeerWait(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
	r.Header.Set(constants.HeaderXOllaPeerWait, "10m; id=made-up")
	sent := func(r *http.Request, endpoint *domain.Endpoint) string {
		out := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		CopyHeaders(out, r, endpoint)
		return out.Header.Get(constants.HeaderXOllaPeerWait)
	}
	peer, host := &domain.Endpoint{Peer: true}, &domain.Endpoint{}
	assert.Empty(t, sent(r, peer), "it is not for a client to ask for")
	r = r.WithContext(domain.WithPeerWait(r.Context(), domain.PeerWait{ID: "x", Longest: 5 * time.Second}))
	assert.Equal(t, "5s; id=x", sent(r, peer))
	assert.Empty(t, sent(r, host))
}

// Neither a host nor another Olla learns which hosts a request was for.
func TestCopyHeaders_NamedHosts(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
	r.Header["x-olla-host"] = []string{"gpu-1"}
	r.Header.Set(constants.HeaderXOllaHost, "gpu-1")
	r = r.WithContext(domain.WithNamedHosts(r.Context(), []string{"gpu-1"}))
	for _, endpoint := range []*domain.Endpoint{{Name: "gpu-1"}, {Name: "peer", Peer: true}} {
		out := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		CopyHeaders(out, r, endpoint)
		for name := range out.Header {
			assert.NotEqual(t, constants.HeaderXOllaHost, http.CanonicalHeaderKey(name))
		}
	}
}

// lineKeeper has no place but in the queue of a peer.
type lineKeeper struct {
	domain.EndpointSelector
	peer    *domain.Endpoint
	tickets []domain.Ticket
	began   int
	closing context.Context
}

func (*lineKeeper) Queues() bool { return true }

func (*lineKeeper) Leave(*domain.Ticket) {}

func (l *lineKeeper) Admit(_ context.Context, ticket *domain.Ticket, endpoints []*domain.Endpoint) (*domain.Place, error) {
	l.tickets = append(l.tickets, *ticket)
	// Once the peer is gone from the endpoints left, the request goes to another host, which
	// has a place of its own and no line.
	there := false
	for _, endpoint := range endpoints {
		there = there || endpoint == l.peer
	}
	if !there {
		return domain.NewPlace(endpoints[0], func() {}), nil
	}
	line := ticket.JoinLine(l.peer.URLString, 20*time.Second)
	place := domain.NewPlace(l.peer, func() {})
	place.Line, place.Closing = &line, l.closing
	place.OnBegin(func() { l.began++ })
	return place, nil
}

func TestExecuteWithRetry_PeerLine(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mark    string
		took    time.Duration
		decline bool
	}{
		{"waited in vain", constants.UnservedWaiting, 20 * time.Second, false},
		{"its queue is full", "true", 0, true},
		{"says that it waited but did not", constants.UnservedWaiting, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
				keeper := &lineKeeper{peer: peer}
				h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true}`))
				progress := domain.NewRequestProgress(domain.RequestAbout{})
				ctx := domain.WithRequestProgress(t.Context(), progress)
				stats := &ports.RequestStats{}
				var ids []string
				err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r.WithContext(ctx), []*domain.Endpoint{peer}, keeper, stats,
					func(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoint *domain.Endpoint, stats *ports.RequestStats) error {
						line, ok := domain.PeerWaitFrom(ctx)
						require.True(t, ok)
						onRequest, _ := domain.PeerWaitFrom(r.Context())
						assert.Equal(t, line, onRequest)
						ids = append(ids, line.ID)
						assert.True(t, progress.Snapshot().InLine)
						if len(ids) < 3 {
							time.Sleep(tt.took)
							return &RefusalError{Endpoint: endpoint.Name, Status: 503, Header: http.Header{"X-Olla-Unserved": {tt.mark}}}
						}
						began := keeper.began
						time.Sleep(4 * time.Second)
						stats.BackendResponseMs = 4000
						NotePeerQueue(ctx, stats, &http.Response{Header: http.Header{"X-Olla-Queue-Time": {"3000ms"}}}, endpoint)
						w.WriteHeader(http.StatusOK)
						assert.Equal(t, began+1, keeper.began, "it does not wait once the answer begins")
						return nil
					})
				require.NoError(t, err)
				assert.Equal(t, []string{ids[0], ids[0], ids[0]}, ids, "its name stays the same")
				last := keeper.tickets[2]
				assert.Equal(t, 2*tt.took, last.Waited)
				assert.Equal(t, tt.decline, last.DeclinedLine(peer.URLString))
				assert.Equal(t, (2*tt.took + 3*time.Second).Milliseconds(), stats.QueueMs)
				assert.True(t, stats.Attempted)
				at := progress.Snapshot()
				assert.Equal(t, time.Second, time.Since(at.Sent), "sent once it had a place there")
				if tt.mark == constants.UnservedWaiting {
					assert.Equal(t, 1, at.Attempts)
				}
			})
		})
	}
}

// A host at the peer may turn the request down for good, such as with a 409.
func TestExecuteWithRetry_PeerLineRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
		own := &domain.Endpoint{Name: "own", URLString: "http://own", Status: domain.StatusHealthy}
		keeper := &lineKeeper{peer: peer}
		h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		tries := 0
		err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, []*domain.Endpoint{peer, own}, keeper, &ports.RequestStats{},
			func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
				if tries++; tries > 1 {
					return nil
				}
				time.Sleep(15 * time.Second)
				return &RefusalError{Endpoint: "peer", Status: http.StatusConflict}
			})
		require.NoError(t, err)
		require.Len(t, keeper.tickets, 2)
		assert.Equal(t, 15*time.Second, keeper.tickets[1].Waited)
	})
}

// An answer in one piece shows nothing until it is complete.
func TestExecuteWithRetry_PeerLineIsOver(t *testing.T) {
	for _, tt := range []struct {
		after time.Duration
		began int
	}{{21 * time.Second, 0}, {25 * time.Second, 1}} {
		synctest.Test(t, func(t *testing.T) {
			peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
			keeper := &lineKeeper{peer: peer}
			h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			progress := domain.NewRequestProgress(domain.RequestAbout{})
			ctx, leave := context.WithCancel(domain.WithRequestProgress(t.Context(), progress))
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r.WithContext(ctx), []*domain.Endpoint{peer}, keeper, &ports.RequestStats{},
				func(ctx context.Context, _ http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					time.Sleep(tt.after)
					assert.Equal(t, tt.began == 0, progress.Snapshot().InLine)
					leave()
					return ctx.Err()
				})
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, tt.began, keeper.began)
			at := progress.Snapshot()
			assert.Equal(t, tt.began, at.Attempts)
			assert.Equal(t, tt.began == 1, at.Host == "peer", "its record names the host that ran it")
		})
	}
}

// A shutdown is not held up by a request that waits elsewhere, but one that runs goes on.
func TestExecuteWithRetry_PeerLineCloses(t *testing.T) {
	for _, begun := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			closing, shutDown := context.WithCancelCause(t.Context())
			refusal := &domain.AdmissionError{Status: http.StatusServiceUnavailable, Reason: "shutting down"}
			time.AfterFunc(3*time.Second, func() { shutDown(refusal) })
			peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
			disc, began := &testDiscoveryService{}, time.Now()
			h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			progress := domain.NewRequestProgress(domain.RequestAbout{})
			ctx := domain.WithRequestProgress(t.Context(), progress)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{peer}, &lineKeeper{peer: peer, closing: closing}, &ports.RequestStats{},
				func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ *domain.Endpoint, _ *ports.RequestStats) error {
					if begun {
						w.WriteHeader(http.StatusOK)
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(10 * time.Second):
						return nil
					}
				})
			if begun {
				require.NoError(t, err)
				assert.Equal(t, 10*time.Second, time.Since(began))
				return
			}
			assert.Same(t, refusal, err)
			assert.Equal(t, 3*time.Second, time.Since(began))
			assert.Nil(t, disc.updatedEndpoint, "it says nothing against the peer")
			assert.Zero(t, progress.Snapshot().Attempts)
		})
	}
}

// A host at the peer may have begun the request, but nothing of the answer has reached the
// client and a request that generates has no side effects, so another host gets one more
// attempt. Where there is none, the request ends there and says so.
func TestExecuteWithRetry_PeerLineBreaks(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cause error
		alone bool // no other host is left
		calls int
		tries int // attempts on the record
	}{
		{"lost", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, false, 2, 2},
		{"closed", io.EOF, false, 2, 2},
		{"lost, and no other host", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true, 1, 1},
		{"closed, and no other host", io.EOF, true, 1, 1},
		{"not reached", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, false, 2, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
			host := &domain.Endpoint{Name: "host", URLString: "http://host", Status: domain.StatusHealthy}
			endpoints := []*domain.Endpoint{peer, host}
			if tt.alone {
				endpoints = []*domain.Endpoint{peer}
			}
			disc, calls := &testDiscoveryService{}, 0
			h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			progress := domain.NewRequestProgress(domain.RequestAbout{})
			ctx := domain.WithRequestProgress(t.Context(), progress)
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r.WithContext(ctx), endpoints, &lineKeeper{peer: peer}, &ports.RequestStats{},
				func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
					if calls++; calls == 1 {
						return tt.cause
					}
					return nil
				})
			assert.Equal(t, tt.calls, calls)
			assert.Equal(t, tt.tries, progress.Snapshot().Attempts, "the record says it was tried again")
			if tt.calls == 1 {
				assert.ErrorIs(t, err, ErrLostAtPeer, "%v", err)
				_, more := errors.AsType[*ExhaustedError](err)
				assert.False(t, more, "nor may the caller send it elsewhere")
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, disc.updatedEndpoint)
			assert.Equal(t, "peer", disc.updatedEndpoint.Name, "a lost link counts once, as ever")
		})
	}
}

// A policy that says a POST is not replayed elsewhere is kept: the request ends at the peer.
func TestExecuteWithRetry_PeerLineBreaksNoReplay(t *testing.T) {
	peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
	host := &domain.Endpoint{Name: "host", URLString: "http://host", Status: domain.StatusHealthy}
	disc, calls := &testDiscoveryService{}, 0
	h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)),
		WithRetryPolicy(config.RetryPolicy{NoNonIdempotent: true}))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, []*domain.Endpoint{peer, host}, &lineKeeper{peer: peer}, &ports.RequestStats{},
		func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
			calls++
			return &net.OpError{Op: "read", Err: syscall.ECONNRESET}
		})
	assert.Equal(t, 1, calls, "it may have begun at the peer, and a POST is not replayed")
	assert.ErrorIs(t, err, ErrLostAtPeer, "%v", err)
}

// lineOrder hands out a place at each of its endpoints in turn; the peer's carries a line.
type lineOrder struct {
	domain.EndpointSelector
	left  []*domain.Endpoint
	peer  *domain.Endpoint
	asked []string
}

func (*lineOrder) Queues() bool { return true }

func (*lineOrder) Leave(*domain.Ticket) {}

func (l *lineOrder) Admit(_ context.Context, ticket *domain.Ticket, _ []*domain.Endpoint) (*domain.Place, error) {
	if len(l.left) == 0 {
		return nil, errors.New("no place left")
	}
	endpoint := l.left[0]
	l.left, l.asked = l.left[1:], append(l.asked, endpoint.Name)
	place := domain.NewPlace(endpoint, func() {})
	if endpoint == l.peer {
		line := ticket.JoinLine(endpoint.URLString, 20*time.Second)
		place.Line = &line
	}
	return place, nil
}

// A line lost at a peer stays lost. What happens at another host afterwards says nothing against
// the peer, and an attempt that was refunded (a breaker that is open, say) leaves the budget for
// one more host, so the answer would otherwise become an ExhaustedError and lose the signal that
// a host at the peer may have begun the request.
func TestExecuteWithRetry_PeerLineBreaksStaysLost(t *testing.T) {
	breaker := &domain.Endpoint{Name: "breaker", URLString: "http://breaker", Status: domain.StatusHealthy}
	peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
	host := &domain.Endpoint{Name: "host", URLString: "http://host", Status: domain.StatusHealthy}
	order := &lineOrder{left: slices.Clone([]*domain.Endpoint{breaker, peer, host}), peer: peer}
	disc := &testDiscoveryService{}
	h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, slices.Clone(order.left), order, &ports.RequestStats{},
		func(_ context.Context, _ http.ResponseWriter, _ *http.Request, endpoint *domain.Endpoint, _ *ports.RequestStats) error {
			if endpoint == breaker {
				return cbOpenErr(endpoint.Name)
			}
			return &net.OpError{Op: "read", Err: syscall.ECONNRESET}
		})
	assert.Equal(t, []string{"breaker", "peer", "host"}, order.asked, "each host gets its one attempt")
	assert.ErrorIs(t, err, ErrLostAtPeer, "%v", err)
	_, more := errors.AsType[*ExhaustedError](err)
	assert.False(t, more, "nor may the caller send it elsewhere")
	require.NotNil(t, disc.updatedEndpoint)
	assert.Equal(t, "host", disc.updatedEndpoint.Name, "the last host is the one counted against")
}

// noPlace gives a place at the peer once, and then ends the wait with err.
type noPlace struct {
	domain.EndpointSelector
	peer *domain.Endpoint
	err  error
}

func (*noPlace) Queues() bool { return true }

func (*noPlace) Leave(*domain.Ticket) {}

func (n *noPlace) Admit(context.Context, *domain.Ticket, []*domain.Endpoint) (*domain.Place, error) {
	if peer := n.peer; peer != nil {
		n.peer = nil
		return domain.NewPlace(peer, func() {}), nil
	}
	return nil, n.err
}

func TestExecuteWithRetry_TooLargeInTheEnd(t *testing.T) {
	timedOut := &domain.AdmissionError{Status: 503, Waited: time.Second}
	for _, tt := range []struct {
		name        string
		err         error
		status      int
		noWait, big bool
	}{
		{"out of time", timedOut, 413, false, true},
		{"shutting down", &domain.AdmissionError{Status: 503}, 413, false, false},
		{"client gone", context.Canceled, 413, false, false},
		{"another refusal", timedOut, 404, false, false},
		{"another way to serve it", timedOut, 413, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
			held := &domain.Endpoint{Name: "held", URLString: "http://held", Status: domain.StatusHealthy}
			h := NewRetryHandler(&testDiscoveryService{}, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
			ctx := domain.WithTicket(t.Context(), &domain.Ticket{NoWait: tt.noWait})
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			err := h.ExecuteWithRetry(ctx, httptest.NewRecorder(), r, []*domain.Endpoint{peer, held}, &noPlace{peer: peer, err: tt.err}, &ports.RequestStats{},
				func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
					return &RefusalError{Endpoint: "peer", Status: tt.status}
				})
			_, big := errors.AsType[*RefusalError](err)
			assert.Equal(t, tt.big, big, "%v", err)
			assert.Equal(t, !tt.big, errors.Is(err, tt.err))
		})
	}
}
