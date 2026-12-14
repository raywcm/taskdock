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
		cleanPath := filepath.Clean(l.path)
		nextPath := cleanPath + ".next"
		_ = os.Remove(nextPath)
		nextFile, err := os.OpenFile(nextPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return 0, err
		}
		old := l.file
		l.file = nil
		if err := old.Close(); err != nil {
			nextFile.Close()
			_ = os.Remove(nextPath)
			return 0, err
		}
		for i := logMaxArchived; i >= 2; i-- {
			src := fmt.Sprintf("%s.%d", cleanPath, i-1)
			dst := fmt.Sprintf("%s.%d", cleanPath, i)
			if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				nextFile.Close()
				_ = os.Remove(nextPath)
				return 0, err
			}
		}
		if err := os.Rename(cleanPath, cleanPath+".1"); err != nil {
			nextFile.Close()
			_ = os.Remove(nextPath)
			return 0, err
		}
		if err := os.Rename(nextPath, cleanPath); err != nil {
			nextFile.Close()
			_ = os.Remove(nextPath)
			return 0, err
		}
		l.file = nextFile
		l.size = 0
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}
func (l *outputLog) Close() error {
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return f.Close()
}
