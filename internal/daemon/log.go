package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	logLimit       = 8 * 1024 * 1024
	logMaxArchived = 3 // output.log + .1, .2, .3 => ~32 MiB bounded retention
)

// Four generations (active + 3 archived) bound disk usage per task to ~32 MiB
// while keeping multi-MiB bursts readable for logs and logs --follow.
type outputLog struct {
	file *os.File
	path string
	size int64
}

func newOutputLog(path string) (*outputLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &outputLog{file: f, path: path, size: info.Size()}, nil
}
func (l *outputLog) Write(p []byte) (int, error) {
	if l.file == nil {
		return 0, os.ErrClosed
	}
	if l.size+int64(len(p)) > logLimit {
		// A failed rotation must not disable logging: keep appending to the
		// current file and retry the rotation on the next write.
		_ = l.rotate()
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}

// rotate replaces the active log with a fresh file while leaving l.file
// untouched until every rename has succeeded.
func (l *outputLog) rotate() error {
	cleanPath := filepath.Clean(l.path)
	nextPath := cleanPath + ".next"
	_ = os.Remove(nextPath)
	nextFile, err := os.OpenFile(nextPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		nextFile.Close()
		_ = os.Remove(nextPath)
		return err
	}
	for i := logMaxArchived; i >= 2; i-- {
		src := fmt.Sprintf("%s.%d", cleanPath, i-1)
		dst := fmt.Sprintf("%s.%d", cleanPath, i)
		if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(err)
		}
	}
	if err := os.Rename(cleanPath, cleanPath+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	if err := os.Rename(nextPath, cleanPath); err != nil {
		_ = os.Rename(cleanPath+".1", cleanPath)
		return fail(err)
	}
	old := l.file
	l.file = nextFile
	l.size = 0
	_ = old.Close()
	return nil
}
func (l *outputLog) Close() error {
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return f.Close()
}
