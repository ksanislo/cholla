package services

import (
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const plainRequest = "GET / HTTP/1.1\r\nHost: x\r\n\r\n"

func serving(t *testing.T) (*HTTPService, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &HTTPService{logger: newTestLogger(), listener: ln, served: make(chan struct{})}
	s.server = &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "answer") })}
	s.arrivals.watch(s.server)
	go func() {
		defer close(s.served)
		_ = s.server.Serve(ln)
	}()
	return s, ln.Addr().String()
}

// A connection that was accepted gets its answer, also if its request comes after the stop has
// begun. http.Server.Shutdown alone would close it without one.
func TestStop_AnswersWhatWasAccepted(t *testing.T) {
	t.Parallel()
	s, addr := serving(t)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	require.Eventually(t, s.arrivals.expected, 5*time.Second, time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(t.Context()) }()
	<-s.served
	time.Sleep(20 * time.Millisecond)
	_, err = io.WriteString(conn, plainRequest)
	require.NoError(t, err)
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "answer")
	require.NoError(t, <-stopped)
}

func TestStop_DoesNotWaitForSilentConnections(t *testing.T) {
	t.Parallel()
	s, addr := serving(t)
	silent, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	require.Eventually(t, s.arrivals.expected, 5*time.Second, time.Millisecond)

	// One that leaves without a request is forgotten, and one that was answered too.
	require.NoError(t, silent.Close())
	require.Eventually(t, func() bool { return !s.arrivals.expected() }, arrivalTime/2, time.Millisecond)
	kept, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer kept.Close()
	_, err = io.WriteString(kept, plainRequest)
	require.NoError(t, err)
	_, err = kept.Read(make([]byte, 10))
	require.NoError(t, err)
	assert.False(t, s.arrivals.expected())
	require.NoError(t, s.Stop(t.Context()))
	assert.Empty(t, s.arrivals.waiting)
}

// Both halves together, as the service wires them: connections without a request do not hold up the
// stop, one whose request comes late is answered, and a running request is finished.
func TestStop_SilentLateAndRunning(t *testing.T) {
	t.Parallel()
	s, addr := serving(t)
	begun, release := make(chan struct{}), make(chan struct{})
	s.server.Handler = s.arrivals.passing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(begun)
			<-release
		}
		_, _ = io.WriteString(w, "answer")
	}))
	dial := func(send string) net.Conn {
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = io.WriteString(conn, send)
		require.NoError(t, err)
		return conn
	}
	running := dial("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n")
	<-begun
	for range 3 {
		dial("")
	}
	late := dial("")
	require.Eventually(t, func() bool {
		s.arrivals.mu.Lock()
		defer s.arrivals.mu.Unlock()
		return len(s.arrivals.waiting) == 4
	}, 5*time.Second, time.Millisecond)

	start := time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(t.Context()) }()
	<-s.served
	_, err := io.WriteString(late, plainRequest)
	require.NoError(t, err)
	answer, err := io.ReadAll(late)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "answer")
	select {
	case <-stopped:
		t.Fatal("the stop did not wait for the running request")
	case <-time.After(arrivalTime + 100*time.Millisecond):
	}
	close(release)
	answer, err = io.ReadAll(running)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "answer")
	require.NoError(t, <-stopped)
	assert.Less(t, time.Since(start), 3*time.Second, "Shutdown alone waits 5 for the silent ones")
}

func TestArrivals_Limit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := arrivals{waiting: map[*arrival]struct{}{{at: time.Now()}: {}}}
		start := time.Now()
		a.wait(t.Context())
		assert.InDelta(t, arrivalTime.Seconds(), time.Since(start).Seconds(), 0.01)
	})
}
