package olla

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// The time that a request waits at a peer does not count against the limit for its headers.
func TestPeerWait_HasTimeForHeaders(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
