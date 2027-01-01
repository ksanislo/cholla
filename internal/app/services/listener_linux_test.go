package services

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notifySocket plays systemd's side and returns what it has received so far.
func notifySocket(t *testing.T) *net.UnixConn {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	return conn
}

func receive(t *testing.T, conn *net.UnixConn) (text string, file *os.File) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf, oob := make([]byte, 256), make([]byte, 256)
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	require.NoError(t, err)
	if messages, parseErr := syscall.ParseSocketControlMessage(oob[:oobn]); parseErr == nil && len(messages) == 1 {
		fds, rightsErr := syscall.ParseUnixRights(&messages[0])
		require.NoError(t, rightsErr)
		require.Len(t, fds, 1)
		file = os.NewFile(uintptr(fds[0]), "kept")
		t.Cleanup(func() { _ = file.Close() })
	}
	return string(buf[:n]), file
}

// TestPassedListener_Child is the next process, started by the test below.
func TestPassedListener_Child(t *testing.T) {
	addr := os.Getenv("TEST_LISTEN_ON")
	if addr == "" {
		t.Skip("only as a child of TestListenerOutlivesItsProcess")
	}
	s := &HTTPService{logger: newTestLogger()}
	ln, err := s.openListener(t.Context(), addr)
	require.NoError(t, err)
	assert.Empty(t, os.Getenv("LISTEN_FDS"))
	conn, err := ln.Accept()
	require.NoError(t, err)
	_, _ = conn.Write([]byte("from the next one"))
	_ = conn.Close()
	// A blocking socket would keep Accept from noticing this.
	done := make(chan error, 1)
	go func() { _, acceptErr := ln.Accept(); done <- acceptErr }()
	_ = ln.Close()
	select {
	case err = <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Accept does not end when the listener is closed")
	}
}

func child(t *testing.T, file *os.File, addr string) *exec.Cmd {
	t.Helper()
	// The shell only puts in the process's own number, as systemd does.
	cmd := exec.Command("/bin/sh", "-c", `LISTEN_PID=$$ exec "$0" -test.run '^TestPassedListener_Child$'`, os.Args[0])
	cmd.Env = append(os.Environ(), "LISTEN_FDS=1", "TEST_LISTEN_ON="+addr)
	cmd.ExtraFiles = []*os.File{file}
	return cmd
}

func TestListenerOutlivesItsProcess(t *testing.T) {
	systemd := notifySocket(t)
	s := &HTTPService{logger: newTestLogger()}
	ln, err := s.openListener(t.Context(), "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()

	text, file := receive(t, systemd)
	assert.Equal(t, "FDSTOREREMOVE=1\nFDNAME=cholla-http", text)
	assert.Nil(t, file)
	text, file = receive(t, systemd)
	assert.Equal(t, "FDSTORE=1\nFDNAME=cholla-http", text)
	require.NotNil(t, file)

	// The first process is gone. Whoever connects now waits for the next one.
	require.NoError(t, ln.Close())
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err, "a connection in between must not be refused")
	defer conn.Close()

	out, err := child(t, file, addr).CombinedOutput()
	require.NoError(t, err, string(out))
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "from the next one", string(answer))
}

func TestPassedListener_OtherAddress(t *testing.T) {
	systemd := notifySocket(t)
	old, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	file, err := old.(*net.TCPListener).File()
	require.NoError(t, err)
	defer file.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := free.Addr().String()
	require.NoError(t, free.Close())

	cmd := child(t, file, addr)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	// The config decides: it listens there, and systemd is told to give the old one up.
	text, _ := receive(t, systemd)
	assert.Equal(t, "FDSTOREREMOVE=1\nFDNAME=cholla-http", text)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	_ = conn.Close()
	require.NoError(t, cmd.Wait(), out.String())
}

func TestHasAddress(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		listen, config string
		want           bool
	}{
		"the same":              {"127.0.0.1:0", "127.0.0.1", true},
		"by name":               {"127.0.0.1:0", "localhost", true},
		"another":               {"127.0.0.1:0", "127.0.0.2", false},
		"everywhere":            {"0.0.0.0:0", "0.0.0.0", true},
		"everywhere, no host":   {"0.0.0.0:0", "", true},
		"wider than the config": {"0.0.0.0:0", "127.0.0.1", false},
		"narrower":              {"127.0.0.1:0", "0.0.0.0", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen("tcp", tt.listen)
			require.NoError(t, err)
			defer ln.Close()
			_, port, err := net.SplitHostPort(ln.Addr().String())
			require.NoError(t, err)
			assert.Equal(t, tt.want, hasAddress(t.Context(), ln, net.JoinHostPort(tt.config, port)))
			assert.False(t, hasAddress(t.Context(), ln, net.JoinHostPort(tt.config, "1")))
		})
	}
}
