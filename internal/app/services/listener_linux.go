package services

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
)

// heldName marks the listener among the descriptors that systemd keeps for this service.
const heldName = "cholla-http"

// firstPassed is the number of the first descriptor that systemd passes on (sd_listen_fds).
const firstPassed = 3

// passedListeners are the listening sockets that systemd gives to this process: the one that
// the process before has left with it (keepListener), or those of a socket unit. They are
// handed out once.
func passedListeners() []net.Listener {
	count, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	mine := os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid())
	for _, name := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(name)
	}
	if err != nil || !mine {
		return nil
	}
	var found []net.Listener
	for fd := firstPassed; fd < firstPassed+count; fd++ {
		syscall.CloseOnExec(fd)
		file := os.NewFile(uintptr(fd), heldName)
		if ln, lnErr := net.FileListener(file); lnErr == nil {
			found = append(found, ln)
		}
		_ = file.Close() // FileListener has a copy of its own
	}
	return found
}

// keepListener leaves a copy of the listener with systemd for the next start, if the service
// asks for that with FileDescriptorStoreMax. Connections that come in between then wait in the
// socket instead of being refused. One that systemd had before is given up, or connections to
// an address that is no longer in the config would wait for ever.
func keepListener(ln net.Listener) error {
	address := os.Getenv("NOTIFY_SOCKET")
	tcp, ok := ln.(*net.TCPListener)
	if address == "" || !ok {
		return nil
	}
	conn, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(conn) }()
	tell := func(text string, rights []byte) error {
		// A leading @ stands for an abstract socket here too.
		if sendErr := syscall.Sendmsg(conn, []byte(text+"\nFDNAME="+heldName), rights, &syscall.SockaddrUnix{Name: address}, 0); sendErr != nil {
			return fmt.Errorf("cannot reach systemd: %w", sendErr)
		}
		return nil
	}
	if err = tell("FDSTOREREMOVE=1", nil); err != nil {
		return err
	}

	// Not File().Fd(), which would make the shared socket blocking.
	raw, err := tcp.SyscallConn()
	if err != nil {
		return err
	}
	var sent error
	if err = raw.Control(func(fd uintptr) { sent = tell("FDSTORE=1", syscall.UnixRights(int(fd))) }); err != nil {
		return err
	}
	return sent
}
