//go:build unix

package history

import (
	"os"
	"syscall"
)

// lockFile takes the lock of a folder, which ends with the process at the latest. busy is set
// if another process has it.
func lockFile(name string) (held *os.File, busy bool, err error) {
	file, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, filePermissions)
	if err != nil {
		return nil, false, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, err == syscall.EWOULDBLOCK, err //nolint:errorlint // an errno as the system gave it
	}
	return file, false, nil
}

// syncFolder makes a rename in folder last through a power cut, if the file system can.
func syncFolder(folder string) {
	if dir, err := os.Open(folder); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
}
