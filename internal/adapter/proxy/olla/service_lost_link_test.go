package olla

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
)

// Where a backend that goes away stops: before it answers at all, after it has sent the
// headers, and in the middle of the answer. Only the first is asked of another host: the headers
// are something sent to the client too, and an answer begun after them cannot be taken back.
//
// The host that goes away is one of Olla's own, so these cover the failover between Olla's own
// hosts, which failed over correctly all along. A request that waited in the line of another Olla
// is a different path, covered by TestExecuteWithRetry_PeerLineBreaks in
// internal/adapter/proxy/core: green here says nothing about it.
const (
	silentHost = iota
	headedHost
	answeredHost
)

// linkGoneBackend reads one request and then goes away, as a host that is restarted does.
func linkGoneBackend(t *testing.T, name string, where int) *domain.Endpoint {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || where == silentHost {
					return
				}
				kind := "application/json"
				if strings.Contains(string(body), `"stream":true`) {
					kind = "text/event-stream"
				}
				head := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: %s\r\nContent-Length: 11\r\n\r\n", kind)
				_, _ = io.WriteString(conn, head)
				if where == answeredHost {
					_, _ = io.WriteString(conn, "hello")
				}
			}()
		}
	}()
	u, err := url.Parse("http://" + ln.Addr().String())
	require.NoError(t, err)
	return &domain.Endpoint{Name: name, URL: u, URLString: u.String(), Status: domain.StatusHealthy}
}

// answeringBackend is a host that would answer, and counts the requests it gets.
type answeringBackend struct {
	*httptest.Server
	asked atomic.Int32
}

func newAnsweringBackend(t *testing.T) (*answeringBackend, *domain.Endpoint) {
	t.Helper()
	backend := &answeringBackend{}
	answer := func(w http.ResponseWriter, r *http.Request) {
		backend.asked.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
	backend.Server = httptest.NewServer(http.HandlerFunc(answer))
	t.Cleanup(backend.Close)
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	return backend, &domain.Endpoint{Name: "answering", URL: u, URLString: backend.URL, Status: domain.StatusHealthy}
}

func newLinkTestService(t *testing.T) (*Service, *demotionRecorder) {
	t.Helper()
	config := &Configuration{}
	config.ConnectionTimeout = time.Second
	config.ResponseTimeout = 5 * time.Second
	config.ReadTimeout = 5 * time.Second
	config.StreamBufferSize = 8192
	disc := &demotionRecorder{}
	svc, err := NewService(disc, &mockEndpointSelector{}, config, nil, nil, createTestLogger())
	require.NoError(t, err)
	t.Cleanup(svc.Cleanup)
	return svc, disc
}

// chatVia sends a request of the kind that makes a host generate, which is the only kind that
// may be sent again although another host may have begun it.
func chatVia(t *testing.T, svc *Service, stream bool, eps ...*domain.Endpoint) (*httptest.ResponseRecorder, error) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"m","stream":%t,"messages":[]}`, stream)
	req := httptest.NewRequest(http.MethodPost, "/olla/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	err := svc.ProxyRequestToEndpointsWithRetry(req.Context(), rec, req, eps, &ports.RequestStats{StartTime: time.Now()}, createTestLogger())
	return rec, err
}

// A host that goes away before it has answered anything costs nothing: another host gets the
// request, streaming or not.
func TestOllaLinkGoneBeforeAnswering_FailsOver(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			gone := linkGoneBackend(t, "gone", silentHost)
			other, answering := newAnsweringBackend(t)
			svc, disc := newLinkTestService(t)

			rec, err := chatVia(t, svc, stream, gone, answering)

			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, `{"ok":true}`, rec.Body.String())
			assert.Equal(t, int32(1), other.asked.Load(), "another host got the request")
			assert.Equal(t, []string{"gone"}, disc.names(), "the link that was lost counts once, as ever")
		})
	}
}

// What has been sent to the client cannot be taken back, so a host that goes away once it has
// begun its answer ends the request there, whatever the client asked for.
func TestOllaLinkGoneOnceAnsweringBegan_NoRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, where := range []struct {
			name string
			at   int
		}{{"after the headers", headedHost}, {"in the answer", answeredHost}} {
			t.Run(fmt.Sprintf("stream=%t %s", stream, where.name), func(t *testing.T) {
				gone := linkGoneBackend(t, "gone", where.at)
				other, answering := newAnsweringBackend(t)

				svc, _ := newLinkTestService(t)
				rec, err := chatVia(t, svc, stream, gone, answering)

				require.Error(t, err, "the answer was cut short")
				assert.Equal(t, http.StatusOK, rec.Code, "the client keeps what it was sent")
				assert.Zero(t, other.asked.Load(), "another answer would follow a part of this one")
			})
		}
	}
}
