package statefolder

import (
	"os"
	"syscall"
)

const errorSharingViolation = syscall.Errno(32)

// lockFile takes the lock of a folder, which ends with the process at the latest. busy is set
// if another process has it. Nobody else can open a file that is shared with nobody.
func lockFile(name string) (held *os.File, busy bool, err error) {
	path, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, false, err
	}
	handle, err := syscall.CreateFile(path, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err == errorSharingViolation, err //nolint:errorlint // an errno as the system gave it
	}
	return os.NewFile(uintptr(handle), name), false, nil
}

// Sync does nothing here, where a folder cannot be written out by itself.
func Sync(string) {}
