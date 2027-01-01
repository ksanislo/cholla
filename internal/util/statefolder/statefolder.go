// Package statefolder keeps a folder that several parts of one Olla write to for that Olla alone.
package statefolder

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

const lockName = "lock"

// ErrInUse means that another Olla writes to the folder.
var ErrInUse = errors.New("another Olla uses this folder")

// Lock is the lock of a folder. All parts of one Olla share it, since the system would take two
// of them for two Ollas.
type Lock struct {
	file    *os.File
	holders map[any]struct{}
	path    string
	mu      sync.Mutex
}

// New returns the lock of the folder at path, which is not taken yet.
func New(path string) *Lock {
	return &Lock{path: path, holders: make(map[any]struct{})}
}

// Path is where the folder is.
func (l *Lock) Path() string { return l.path }

// Hold takes the lock for holder until it calls Release, and makes the folder if need be. It is
// ErrInUse if another Olla has it. To call it again does no harm, and notices a folder that was
// removed and made anew, whose lock somebody else may have.
func (l *Lock) Hold(holder any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	name := filepath.Join(l.path, lockName)
	if l.file != nil && !isAt(l.file, name) {
		l.drop()
	}
	if l.file == nil {
		if err := os.MkdirAll(l.path, 0o700); err != nil {
			return err
		}
		file, busy, err := lockFile(name)
		switch {
		case busy:
			return ErrInUse
		case err != nil:
			return err
		}
		l.file = file
	}
	l.holders[holder] = struct{}{}
	return nil
}

// Release gives the lock up once nobody else here holds it.
func (l *Lock) Release(holder any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if delete(l.holders, holder); len(l.holders) == 0 {
		l.drop()
	}
}

// drop is called with mu held.
func (l *Lock) drop() {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

func isAt(file *os.File, name string) bool {
	held, err := file.Stat()
	if err != nil {
		return false
	}
	there, err := os.Stat(name)
	return err == nil && os.SameFile(held, there)
}
