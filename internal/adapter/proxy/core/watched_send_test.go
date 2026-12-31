package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/proxy/common"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

func hangUp(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		_ = conn.(*net.TCPConn).SetLinger(0) //nolint:forcetypeassert // a plain test server
		_ = conn.Close()
	}
}

// Whether a host may have begun decides whether the request may be sent again.
func TestTraceConnReuse_KnowsWhatWasNotSent(t *testing.T) {
	early := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hangUp(w) }))
	defer early.Close()
	late := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hangUp(w)
	}))
	defer late.Close()
	noTLS, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer noTLS.Close()
	go func() {
		for {
			conn, err := noTLS.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	badCert := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	badCert.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	defer badCert.Close()

	const large = 32 << 20 // more than the buffers on the way take
	for _, tt := range []struct {
		name, url    string
		size         int
		peer         bool
		sent, midway bool
	}{
		{"refused halfway", early.URL, large, true, false, true},
		{"by a host, which may begin early", early.URL, large, false, true, false},
		{"small enough to have arrived", early.URL, 10, true, true, false},
		{"lost after all of it", late.URL, large, true, true, false},
		{"no TLS handshake", "https://" + noTLS.Addr().String(), 10, false, false, false},
		{"unknown certificate", badCert.URL, 10, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tt.url, bytes.NewReader(make([]byte, tt.size)))
			require.NoError(t, err)
			req, trace := TraceConnReuse(req, tt.peer)
			resp, err := transport.RoundTrip(req)
			if err == nil {
				resp.Body.Close()
			}
			require.Error(t, err)
			err = common.MakeUserFriendlyError(trace.Classify(err), time.Second, "backend", 0)
			assert.Equal(t, tt.sent, !neverReachedBackend(err), "%v", err)
			assert.Equal(t, tt.midway, IsStaleConnError(err), "%v", err)
			assert.True(t, tt.sent || IsConnectionError(err), "it may be sent elsewhere: %v", err)
		})
	}
}

func TestWatchedSend(t *testing.T) {
	const size = 100
	open := func() (*http.Request, *watchedSend) {
		req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		SetReplayableBody(req, make([]byte, size))
		req.Body, _ = req.GetBody()
		return req, watchSend(req)
	}
	part := make([]byte, size-1)

	req, s := open()
	_, err := io.ReadFull(req.Body, part)
	require.NoError(t, err)
	assert.True(t, s.stop())
	n, err := req.Body.Read(part)
	assert.Zero(t, n, "the rest must not follow")
	require.Error(t, err)

	req, s = open()
	_, err = io.ReadFull(req.Body, make([]byte, size))
	require.NoError(t, err)
	again, err := req.GetBody()
	require.NoError(t, err)
	_, err = io.ReadFull(again, part)
	require.NoError(t, err)
	assert.False(t, s.stop(), "the first try had all of it")
}

func TestExecuteWithRetry_RefusedHalfway(t *testing.T) {
	peer := &domain.Endpoint{Name: "peer", URLString: "http://peer", Peer: true, Status: domain.StatusHealthy}
	host := &domain.Endpoint{Name: "host", URLString: "http://host", Status: domain.StatusHealthy}
	disc, calls := &testDiscoveryService{}, 0
	h := NewRetryHandler(disc, logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler)))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{}`)))
	stats := &ports.RequestStats{}
	err := h.ExecuteWithRetry(t.Context(), httptest.NewRecorder(), r, []*domain.Endpoint{peer, host}, &lineKeeper{peer: peer}, stats,
		func(context.Context, http.ResponseWriter, *http.Request, *domain.Endpoint, *ports.RequestStats) error {
			if calls++; calls == 1 {
				return &common.NotSentError{Err: errors.New("connection reset"), Midway: true}
			}
			assert.False(t, stats.Attempted)
			return nil
		})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Nil(t, disc.updatedEndpoint, "the peer stays healthy")
}
