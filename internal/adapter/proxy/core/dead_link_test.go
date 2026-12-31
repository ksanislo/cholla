package core

import (
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/proxy/common"
)

func TestLinkJudge(t *testing.T) {
	t.Parallel()

	type reading struct {
		at      time.Duration
		repeats int
		lastAck time.Duration
		dead    bool
	}
	for name, readings := range map[string][]reading{
		"quiet for an hour": {
			{at: 0, lastAck: time.Minute},
			{at: time.Hour, lastAck: time.Hour},
		},
		"nothing acknowledged": {
			{at: 0, repeats: 1, lastAck: time.Second},
			{at: 8 * time.Second, repeats: 5, lastAck: 9 * time.Second},
			{at: 10 * time.Second, repeats: 6, lastAck: 11 * time.Second, dead: true},
		},
		"a short interruption after a quiet hour": {
			{at: 0, repeats: 2, lastAck: time.Hour},
			{at: 2 * time.Second, repeats: 3, lastAck: time.Hour},
			{at: 4 * time.Second, lastAck: time.Second},
			{at: 20 * time.Second, repeats: 1, lastAck: 17 * time.Second},
		},
		"one probe unanswered, the next a minute away": {
			{at: 0, repeats: 1, lastAck: time.Second},
			{at: 50 * time.Second, repeats: 1, lastAck: 51 * time.Second},
			{at: 60 * time.Second, lastAck: 0},
		},
		"receiver full but answering every probe": {
			{at: 0, repeats: 1, lastAck: 30 * time.Second},
			{at: 30 * time.Second, repeats: 1, lastAck: 29 * time.Second},
			{at: 60 * time.Second, repeats: 1, lastAck: 29 * time.Second},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			judge := linkJudge{deadAfter: 10 * time.Second}
			for _, r := range readings {
				require.Equal(t, r.dead, judge.dead(start.Add(r.at), tcpProgress{repeats: r.repeats, lastAck: r.lastAck}), "after %s", r.at)
			}
		})
	}
}

// A host that is alive but reads nothing for a long time, as while it loads a model, keeps
// its connection. This is what rules out TCP_USER_TIMEOUT.
func TestWatchLink_KeepsSlowReader(t *testing.T) {
	t.Parallel()

	const deadAfter = 300 * time.Millisecond
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	const size = 32 << 20 // more than the socket buffers hold
	read := make(chan int64, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			read <- -1
			return
		}
		defer conn.Close()
		time.Sleep(6 * deadAfter)
		n, _ := io.Copy(io.Discard, conn)
		read <- n
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	watched := watchLink(conn.(*net.TCPConn), 10*time.Millisecond, deadAfter)
	_, err = watched.Write(make([]byte, size))
	require.NoError(t, err)
	require.NoError(t, watched.Close())
	require.Equal(t, int64(size), <-read)
}

func TestDeadLinkFailsOver(t *testing.T) {
	t.Parallel()

	c := &watchedConn{Conn: &net.TCPConn{}, done: make(chan struct{})}
	require.ErrorIs(t, c.explain("read", net.ErrClosed), net.ErrClosed)
	keepAlive := c.explain("read", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT})
	c.dead.Store(true)
	for _, cause := range []error{keepAlive, c.explain("read", net.ErrClosed)} {
		require.ErrorIs(t, cause, ErrLinkDead)
		// What the engines hand to the retry handler.
		err := common.MakeUserFriendlyError(fmt.Errorf("round trip: %w", cause), 14*time.Second, "backend", time.Hour)
		require.True(t, IsConnectionError(err))
		require.False(t, IsStaleConnError(err))
	}
}
