//go:build !linux || 386 || s390x

package core

import "syscall"

// readTCPProgress is not available here, so only keep-alive notices a dead link.
func readTCPProgress(syscall.RawConn) (tcpProgress, bool) {
	return tcpProgress{}, false
}
