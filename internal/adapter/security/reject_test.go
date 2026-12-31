package security

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/stats"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

type countedBody struct {
	io.ReadCloser
	read *atomic.Int64
}

func (c countedBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// limitedServer allows one small request per address. What it has read of the last body is in
// read.
func limitedServer(t *testing.T, via bool) (srv *httptest.Server, read *atomic.Int64) {
	t.Helper()
	log := logger.NewPlainStyledLogger(slog.New(slog.DiscardHandler))
	cfg := &config.Config{}
	cfg.Server.RateLimits = config.ServerRateLimits{PerIPRequestsPerMinute: 1, BurstSize: 1}
	cfg.Server.RequestLimits = config.ServerRequestLimits{MaxBodySize: 1000}
	_, adapters := NewSecurityServices(cfg, stats.NewCollector(log), log)
	t.Cleanup(adapters.Stop)
	h := adapters.CreateChainMiddleware(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	read = &atomic.Int64{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read.Store(0)
		r.Body, r.RemoteAddr = countedBody{r.Body, read}, r.Header.Get("From-Addr")
		if via {
			r = r.WithContext(domain.WithViaOlla(r.Context()))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, read
}

// Another Olla passes an unmarked refusal on to its client, although no host saw the request.
func TestReject_TellsAnotherOlla(t *testing.T) {
	for _, via := range []bool{true, false} {
		srv, read := limitedServer(t, via)
		send := func(ip string, size int) (int, string) {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(strings.Repeat("x", size)))
			require.NoError(t, err)
			r.Header.Set("From-Addr", ip+":1")
			resp, err := http.DefaultClient.Do(r)
			require.NoError(t, err)
			defer resp.Body.Close()
			return resp.StatusCode, resp.Header.Get(constants.HeaderXOllaUnserved)
		}
		status, mark := send("192.0.2.1", 900)
		require.Equal(t, http.StatusOK, status)
		assert.Empty(t, mark)

		for _, tt := range []struct {
			ip           string
			size, status int
		}{
			{"192.0.2.1", 900, http.StatusTooManyRequests},
			{"192.0.2.2", 100_000, http.StatusRequestEntityTooLarge},
		} {
			status, mark = send(tt.ip, tt.size)
			require.Equal(t, tt.status, status)
			assert.Equal(t, via, mark == "true")
			assert.Equal(t, via, read.Load() == int64(tt.size), "an unread body can end in a reset instead of the answer")
		}
	}
}

func TestReject_ReadsNoEndlessBody(t *testing.T) {
	defer func(d time.Duration) { maxDrainTime = d }(maxDrainTime)
	maxDrainTime = 300 * time.Millisecond
	srv, _ := limitedServer(t, true)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	began := time.Now()
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nFrom-Addr: 192.0.2.3:1\r\nContent-Length: 5000\r\n\r\n")
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				_, _ = conn.Write([]byte("x"))
			}
		}
	}()
	require.NoError(t, conn.SetReadDeadline(began.Add(5*time.Second)))
	answer := make([]byte, 12)
	_, err = io.ReadFull(conn, answer)
	require.NoError(t, err)
	assert.Equal(t, "HTTP/1.1 413", string(answer))
	assert.Less(t, time.Since(began), 3*time.Second)
}
