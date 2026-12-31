package olla

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// The time that a request waits at a peer does not count against the limit for its headers.
func TestPeerWait_HasTimeForHeaders(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One left open could break just as the next request that may wait is sent on it.
		assert.Equal(t, r.Header.Get(constants.HeaderXOllaPeerWait) != "", r.Close)
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	u, err := url.Parse(slow.URL)
	require.NoError(t, err)
	peer := &domain.Endpoint{Name: "peer", URL: u, URLString: slow.URL, Status: domain.StatusHealthy, Peer: true}
	svc := newEOFTestService(t, &demotionRecorder{})
	usual := svc.getOrCreateEndpointPool(peer.Name).transport
	assert.Equal(t, usual.ResponseHeaderTimeout+domain.PeerWaitLongest, svc.poolForWaiting(peer.Name).transport.ResponseHeaderTimeout)
	usual.ResponseHeaderTimeout = 50 * time.Millisecond

	for _, tt := range []struct{ asks, peer, ok bool }{
		{false, true, false},
		{true, true, true},
		{true, false, false}, // at the peer itself, on the way to its host
	} {
		peer.Peer = tt.peer
		ctx := t.Context()
		if tt.asks {
			ctx = domain.WithPeerWait(ctx, domain.PeerWait{ID: "x", Longest: time.Second})
		}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}")).WithContext(ctx)
		w := httptest.NewRecorder()
		err := svc.ProxyRequestToEndpoints(ctx, w, r, []*domain.Endpoint{peer}, &ports.RequestStats{StartTime: time.Now()}, svc.Logger)
		assert.Equal(t, tt.ok, err == nil, "%+v: %v", tt, err)
	}
}

// With an idempotency key the transport sends a request again by itself. Only then is a
// host's "not now" no proof that no host has begun.
func TestIdempotencyKey_KnowsWhatWasSent(t *testing.T) {
	for _, breaks := range []bool{false, true} {
		var calls atomic.Int32
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch call := calls.Add(1); {
			case call == 1:
				w.WriteHeader(http.StatusOK) // leaves a connection to be used again
			case call == 2 && breaks:
				panic(http.ErrAbortHandler)
			default:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		defer host.Close()
		u, err := url.Parse(host.URL)
		require.NoError(t, err)
		endpoint := &domain.Endpoint{Name: "h", URL: u, URLString: host.URL, Status: domain.StatusHealthy}
		svc := newEOFTestService(t, &demotionRecorder{})
		send := func() bool {
			stats := &ports.RequestStats{StartTime: time.Now()}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("Idempotency-Key", "k")
			_ = svc.ProxyRequestToEndpoints(t.Context(), httptest.NewRecorder(), r, []*domain.Endpoint{endpoint}, stats, svc.Logger)
			return stats.Attempted
		}
		require.True(t, send())
		assert.Equal(t, breaks, send(), "whether a host may have begun")
		if breaks {
			assert.GreaterOrEqual(t, calls.Load(), int32(3), "the transport did not send it again")
		}
	}
}
