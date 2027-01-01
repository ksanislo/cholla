package services

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A connection that never sent a request must not hold up the stop, and a request that is being
// answered is not touched by it.
func TestStopDoesNotWaitForSilentConnections(t *testing.T) {
	t.Parallel()
	silent := newSilentConns()
	begun, release := make(chan struct{}), make(chan struct{})
	server := &http.Server{ReadHeaderTimeout: time.Minute, ConnState: silent.note, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(begun)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	server.RegisterOnShutdown(silent.closeAll)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(listener) }()
	dial := func(send string) net.Conn {
		conn, dialErr := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
		require.NoError(t, dialErr)
		t.Cleanup(func() { _ = conn.Close() })
		_, dialErr = io.WriteString(conn, send)
		require.NoError(t, dialErr)
		return conn
	}
	for range 3 {
		dial("")
	}
	running := dial("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	<-begun

	began := time.Now()
	ended := make(chan error, 1)
	go func() { ended <- server.Shutdown(t.Context()) }()
	select {
	case <-ended:
		t.Fatal("the stop did not wait for the running request")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	resp, err := http.ReadResponse(bufio.NewReader(running), nil)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, "done", string(body))
	require.NoError(t, <-ended)
	assert.Less(t, time.Since(began), 3*time.Second, "Shutdown alone takes 5")
}
