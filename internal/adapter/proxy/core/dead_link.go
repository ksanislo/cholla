package core

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// A request waiting for a long prompt may hear nothing for many minutes, so silence says
// nothing about its host, and response timeouts are too long to help when a link dies.
// The host's kernel does: it acknowledges data and keep-alive probes however busy the
// program is. A connection is given up only when those acknowledgements stop.
//
// TCP_USER_TIMEOUT would be simpler, but it also ends connections whose receiver is alive
// and merely slow to read, such as a server that loads a model with a large prompt in its
// socket buffer.
const (
	keepAliveInterval = 3 * time.Second
	keepAliveCount    = 3

	// linkDeadAfter is how long sent data may go unacknowledged while the kernel repeats it.
	linkDeadAfter = 10 * time.Second
	// linkDeadRepeats must also have gone unanswered. A live host with a full buffer may
	// leave a single probe unanswered (Linux limits how often it repeats an
	// acknowledgement), and the next probe can be a minute away.
	linkDeadRepeats  = 3
	linkPollInterval = 2 * time.Second
)

// ErrLinkDead means the host's kernel stopped acknowledging data on an open connection.
var ErrLinkDead = errors.New("endpoint stopped acknowledging data, the link to it is presumed dead")

// DialBackend opens a connection to a backend that ends by itself once the link is dead.
// keepAlive is how long the connection may be quiet before the first probe.
func DialBackend(ctx context.Context, network, addr string, timeout, keepAlive time.Duration) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: keepAlive,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   keepAlive > 0,
			Idle:     keepAlive,
			Interval: keepAliveInterval,
			Count:    keepAliveCount,
		},
	}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn, nil
	}
	// Only a matter of latency, so a failure is not worth losing the connection.
	_ = tcp.SetNoDelay(true)
	return watchLink(tcp, linkPollInterval, linkDeadAfter), nil
}

// tcpProgress is what the kernel knows about unanswered data on a connection.
type tcpProgress struct {
	// repeats counts retransmissions and window probes since the last acknowledgement.
	repeats int
	lastAck time.Duration
}

// linkJudge decides from successive readings whether a link is dead.
type linkJudge struct {
	stuckSince time.Time
	deadAfter  time.Duration
}

// dead reports whether data has gone unacknowledged for deadAfter. The time counts from the
// first reading that saw it: lastAck alone is also long after a quiet spell, when the first
// lost packet of a live connection must not end it.
func (j *linkJudge) dead(now time.Time, p tcpProgress) bool {
	if p.repeats == 0 {
		j.stuckSince = time.Time{}
		return false
	}
	if j.stuckSince.IsZero() || p.lastAck < now.Sub(j.stuckSince) {
		j.stuckSince = now
		return false
	}
	return p.repeats >= linkDeadRepeats && now.Sub(j.stuckSince) >= j.deadAfter
}

// watchedConn is a backend connection that is closed when its link is found dead.
type watchedConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
	dead atomic.Bool
}

func watchLink(tcp *net.TCPConn, every, deadAfter time.Duration) net.Conn {
	c := &watchedConn{Conn: tcp, done: make(chan struct{})}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return c
	}
	if _, ok := readTCPProgress(raw); !ok {
		return c // not this platform; keep-alive still covers quiet connections
	}

	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		judge := linkJudge{deadAfter: deadAfter}
		for {
			select {
			case <-c.done:
				return
			case now := <-ticker.C:
				p, ok := readTCPProgress(raw)
				if !ok {
					return
				}
				if judge.dead(now, p) {
					c.dead.Store(true)
					_ = c.Close()
					return
				}
			}
		}
	}()
	return c
}

func (c *watchedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	return n, c.explain("read", err)
}

func (c *watchedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	return n, c.explain("write", err)
}

func (c *watchedConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// explain names a dead link as such. The connection was closed here, or keep-alive ended it:
// that ETIMEDOUT would pass for a host that is slow to answer, which is not tried elsewhere.
func (c *watchedConn) explain(op string, err error) error {
	if err == nil || (!c.dead.Load() && !errors.Is(err, syscall.ETIMEDOUT)) {
		return err
	}
	return &net.OpError{Op: op, Net: "tcp", Addr: c.RemoteAddr(), Err: ErrLinkDead}
}
