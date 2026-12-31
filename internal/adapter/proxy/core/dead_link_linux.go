//go:build linux && !386 && !s390x

package core

import (
	"syscall"
	"time"
	"unsafe"
)

// readTCPProgress returns false once the connection is closed.
func readTCPProgress(raw syscall.RawConn) (tcpProgress, bool) {
	var info syscall.TCPInfo
	var errno syscall.Errno
	size := uint32(syscall.SizeofTCPInfo)
	err := raw.Control(func(fd uintptr) {
		//nolint:gosec // the standard library has no wrapper for TCP_INFO
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, syscall.TCP_INFO,
			uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&size)), 0)
	})
	if err != nil || errno != 0 {
		return tcpProgress{}, false
	}
	return tcpProgress{
		repeats: int(info.Retransmits) + int(info.Probes),
		lastAck: time.Duration(info.Last_ack_recv) * time.Millisecond,
	}, true
}
