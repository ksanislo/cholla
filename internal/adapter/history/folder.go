package history

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	folderPermissions = 0o700
	filePermissions   = 0o600

	// filePrefix has the version of the format, so that an Olla with another one neither reads
	// nor changes these files.
	filePrefix = "history-v1-"
	fileSuffix = ".jsonl"
	tempName   = "writing.tmp"
	lockName   = "lock"

	keptDays = 90
	// maxFileSize and maxFolderSize are far more than the entries of a usual day and of all
	// days take.
	maxFileSize   = 8 << 20
	maxFolderSize = 64 << 20
	maxLineSize   = 64 << 10
)

// errInUse means that another Olla writes to the folder.
var errInUse = errors.New("another Olla uses this folder")

// folder is where the files are. The lock is held from open on.
type folder struct {
	lock *os.File
	// aged is when a file last went because of its age, on a clock that nobody sets.
	aged time.Time
	path string
}

func (f *folder) open() error {
	if f.lock != nil {
		return nil
	}
	if err := os.MkdirAll(f.path, folderPermissions); err != nil {
		return err
	}
	lock, busy, err := lockFile(filepath.Join(f.path, lockName))
	switch {
	case busy:
		return errInUse
	case err != nil:
		return err
	}
	f.lock = lock
	return nil
}

func (f *folder) close() {
	if f.lock != nil {
		_ = f.lock.Close()
		f.lock = nil
	}
}

func (f *folder) fileOf(day time.Time) string {
	return filepath.Join(f.path, filePrefix+day.Format(time.DateOnly)+fileSuffix)
}

// dayFile is a file that is there.
type dayFile struct {
	day  time.Time
	size int64
}

// days lists the files, oldest first.
func (f *folder) days() ([]dayFile, error) {
	found, err := os.ReadDir(f.path)
	if err != nil {
		return nil, err
	}
	var days []dayFile
	for _, file := range found {
		date, isOurs := strings.CutPrefix(file.Name(), filePrefix)
		date, hasSuffix := strings.CutSuffix(date, fileSuffix)
		day, err := time.Parse(time.DateOnly, date)
		if !isOurs || !hasSuffix || err != nil || !file.Type().IsRegular() {
			continue
		}
		if info, err := file.Info(); err == nil {
			days = append(days, dayFile{day: day, size: info.Size()})
		}
	}
	slices.SortFunc(days, func(x, y dayFile) int { return x.day.Compare(y.day) })
	return days, nil
}

// read calls each with every entry of day that can be read, and with its line. A day without a
// file has none. Lines that are damaged are left out. An error of each ends it.
func (f *folder) read(day time.Time, each func(e *entry, line []byte, pure bool) error) (damaged int, err error) {
	file, err := os.Open(f.fileOf(day))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	lines := bufio.NewReaderSize(io.LimitReader(file, 2*maxFileSize), maxLineSize)
	for {
		line, readErr := lines.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			for errors.Is(readErr, bufio.ErrBufferFull) { // skip what no entry can be
				_, readErr = lines.ReadSlice('\n')
			}
			line = []byte("x")
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			if e, pure, parseErr := parseEntry(line, day); parseErr == nil {
				if err = each(e, line, pure); err != nil {
					return damaged, err
				}
			} else {
				damaged++
			}
		}
		if errors.Is(readErr, io.EOF) {
			return damaged, nil
		}
		if readErr != nil {
			return damaged, readErr
		}
	}
}

// write puts text in the place of day's file, or leaves that as it was.
func (f *folder) write(day time.Time, text []byte) error {
	temp := filepath.Join(f.path, tempName)
	if err := writeFile(temp, text); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, f.fileOf(day)); err != nil {
		_ = os.Remove(temp)
		return err
	}
	syncFolder(f.path)
	return nil
}

// writeFile makes a new file. What is left of an earlier try goes first: it could also be a link
// to a file elsewhere, which must not be written to.
func writeFile(name string, text []byte) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePermissions)
	if err != nil {
		return err
	}
	_, err = file.Write(text)
	return errors.Join(err, file.Sync(), file.Close())
}

// prune deletes the oldest file if it is too old, or if all together are too large. That of
// today stays.
//
// The age counts from the newest file before today's, and only one file a day goes because of
// it while there are no more than keptDays, so that a clock that is wrong for a while costs
// next to nothing.
func (f *folder) prune(now time.Time) error {
	days, err := f.days()
	if err != nil {
		return err
	}
	var size int64
	for _, file := range days {
		size += file.size
	}
	today := dayOf(now)
	var newest time.Time
	for _, file := range days {
		if file.day.Before(today) {
			newest = file.day
		}
	}
	if newest.IsZero() {
		return nil
	}
	if size <= maxFolderSize {
		tooOld := newest.Sub(days[0].day) >= (keptDays-1)*24*time.Hour
		if !tooOld || len(days) <= keptDays && !f.aged.IsZero() && time.Since(f.aged) < 24*time.Hour {
			return nil
		}
		f.aged = time.Now()
	}
	return os.Remove(f.fileOf(days[0].day))
}

// notWritable reports whether err means that Olla may not write there at all, rather than that
// something is wrong at the moment.
func notWritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.ENOTDIR)
}

// explain says what is wrong without the path, which the page shows as well.
func explain(err error) string {
	if path, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Sprintf("%s: %v", path.Op, path.Err)
	}
	if link, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Sprintf("%s: %v", link.Op, link.Err)
	}
	return err.Error()
}
