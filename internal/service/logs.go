package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

const logMaxArchived = 3

var errLogRotated = errors.New("output logs rotated during read")

func (m *Manager) Logs(ctx context.Context, ref string, raw bool, tail int) ([]byte, error) {
	if tail < 0 {
		return nil, errors.New("tail must be non-negative")
	}
	r, err := m.Resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	path, err := m.Store.Path(r.Spec.ID, "output.log")
	if err != nil {
		return nil, err
	}
	var data []byte
	var cut bool
	for attempt := range 10 {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		data, cut, err = readLogSnapshot(path, int64(tail))
		if !errors.Is(err, errLogRotated) {
			break
		}
		if attempt >= 2 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	if err != nil || raw {
		return data, err
	}
	// A byte tail can begin midway through a UTF-8 rune. Raw logs retain
	// those bytes, while the text view omits the partial character.
	for cut && len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	var filter logFilter
	return filter.clean(data), nil
}

// LogsLines returns the last N complete lines of retained task output without
// reading the entire bounded log into memory. It grows a tail window from the
// end of the retained stream until it covers N+1 newlines, seeding the text
// parser just before that window so escape sequences and UTF-8 runes at the
// cut stay intact.
func (m *Manager) LogsLines(ctx context.Context, ref string, raw bool, lines int) ([]byte, error) {
	if lines < 0 {
		return nil, &Error{Code: CodeInvalidRequest, Message: "lines must be non-negative"}
	}
	if lines == 0 {
		return nil, nil
	}
	const initialWindow = 4 * 1024
	const parserContext = 64 * 1024
	const maxWindow = 64 * 1024 * 1024
	window := initialWindow
	for {
		readTail := window + parserContext
		rawTail, err := m.Logs(ctx, ref, true, readTail)
		if err != nil {
			return nil, err
		}
		if len(rawTail) < readTail {
			if raw {
				return tailLinesBytes(rawTail, lines), nil
			}
			var filter logFilter
			return tailLinesBytes(filter.clean(rawTail), lines), nil
		}
		prefixLen := len(rawTail) - window
		if prefixLen < 0 {
			prefixLen = 0
		}
		prefix, data := rawTail[:prefixLen], rawTail[prefixLen:]
		if raw {
			if bytes.Count(data, []byte{'\n'}) > lines {
				return tailLinesBytes(data, lines), nil
			}
		} else {
			var filter logFilter
			if len(prefix) > 0 {
				_ = filter.clean(prefix)
			}
			cleaned := filter.clean(data)
			if bytes.Count(cleaned, []byte{'\n'}) > lines {
				return tailLinesBytes(cleaned, lines), nil
			}
		}
		if window >= maxWindow {
			all, err := m.Logs(ctx, ref, raw, 0)
			if err != nil {
				return nil, err
			}
			return tailLinesBytes(all, lines), nil
		}
		window *= 2
	}
}

func tailLinesBytes(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return nil
	}
	end := len(data)
	if data[end-1] == '\n' {
		end--
	}
	count := 0
	for i := end - 1; i >= 0; i-- {
		if data[i] == '\n' {
			count++
			if count == n {
				return data[i+1:]
			}
		}
	}
	return data
}

func readLogSnapshot(path string, tail int64) ([]byte, bool, error) {
	current, currentInfo, err := openLogSnapshot(path)
	if err != nil {
		return nil, false, err
	}
	if current != nil {
		defer current.Close()
	}
	return readOpenedLogTail(path, tail, current, currentInfo)
}

func readOpenedLogTail(path string, tail int64, current *os.File, currentInfo os.FileInfo) ([]byte, bool, error) {
	var currentSize int64
	if current != nil {
		currentSize = currentInfo.Size()
		if tail > 0 && currentSize > tail {
			data, err := io.ReadAll(io.NewSectionReader(current, currentSize-tail, tail))
			return data, true, err
		}
	}

	type archivedGen struct {
		file *os.File
		info os.FileInfo
	}
	var archived []archivedGen // newest (.1) to oldest (.logMaxArchived)
	defer func() {
		for _, g := range archived {
			g.file.Close()
		}
	}()
	needed := tail - currentSize
	for i := 1; i <= logMaxArchived; i++ {
		if tail > 0 && needed <= 0 {
			break
		}
		f, info, err := openLogSnapshot(fmt.Sprintf("%s.%d", path, i))
		if err != nil {
			if isUnsafeLog(err) {
				warnUnsafeLog(err)
				continue
			}
			return nil, false, err
		}
		if f == nil {
			break
		}
		// Detect rotation between opens (duplicate inode with current or an earlier archive).
		if current != nil && os.SameFile(info, currentInfo) {
			f.Close()
			return nil, false, errLogRotated
		}
		for _, prev := range archived {
			if os.SameFile(info, prev.info) {
				f.Close()
				return nil, false, errLogRotated
			}
		}
		archived = append(archived, archivedGen{file: f, info: info})
		if tail > 0 {
			needed -= info.Size()
		}
	}
	if len(archived) > 0 {
		now, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			// Mid-rotation rename window: retry once active log path is restored.
			return nil, false, errLogRotated
		}
		if err != nil {
			return nil, false, err
		}
		if current == nil || !os.SameFile(now, currentInfo) {
			return nil, false, errLogRotated
		}
	}

	var output bytes.Buffer
	var cut bool
	remaining := tail - currentSize
	// Compute how many bytes to read from each archived generation (oldest -> newest).
	starts := make([]int64, len(archived))
	if tail > 0 {
		rem := remaining
		for i := 0; i < len(archived); i++ {
			sz := archived[i].info.Size()
			if rem >= sz {
				starts[i] = 0
				rem -= sz
			} else {
				starts[i] = sz - rem
				rem = 0
				if starts[i] > 0 || i+1 < len(archived) {
					cut = true
				}
			}
		}
	}
	for i := len(archived) - 1; i >= 0; i-- {
		sz := archived[i].info.Size()
		start := starts[i]
		if start >= sz {
			continue
		}
		if _, err := io.Copy(&output, io.NewSectionReader(archived[i].file, start, sz-start)); err != nil {
			return nil, false, err
		}
	}
	if current != nil {
		if _, err := io.Copy(&output, io.NewSectionReader(current, 0, currentSize)); err != nil {
			return nil, false, err
		}
	}
	return output.Bytes(), cut, nil
}

func openLogSnapshot(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
		err = &unsafeLogError{Path: path, Mode: info.Mode()}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

type unsafeLogError struct {
	Path string
	Mode os.FileMode
}

func (e *unsafeLogError) Error() string {
	return fmt.Sprintf("unsafe output log %s (mode %04o, want 0600); run chmod 600 %q to fix", e.Path, e.Mode.Perm(), e.Path)
}

func (e *unsafeLogError) ErrorCode() string { return CodePermissionDenied }

func isUnsafeLog(err error) bool {
	var unsafe *unsafeLogError
	return errors.As(err, &unsafe)
}

func warnUnsafeLog(err error) {
	fmt.Fprintln(os.Stderr, "TaskDock: skipping", err)
}

// Both log readers use the same streaming terminal parser. It retains partial
// UTF-8 characters and control strings across read and rotation boundaries.
type logFilter struct {
	parser *ansi.Parser
	text   []byte
}

func (f *logFilter) clean(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	if f.parser == nil {
		// Strip control strings without buffering their payloads.
		f.parser = new(ansi.Parser)
		f.parser.SetParamsSize(1)
		f.parser.SetDataSize(1)
		f.parser.SetHandler(ansi.Handler{
			Print: func(r rune) {
				if !unicode.IsControl(r) {
					f.text = utf8.AppendRune(f.text, r)
				}
			},
			Execute: func(b byte) {
				if b == '\n' || b == '\r' || b == '\t' {
					f.text = append(f.text, b)
				}
			},
		})
	}
	f.text = make([]byte, 0, len(data))
	for _, b := range data {
		f.parser.Advance(b)
	}
	text := f.text
	f.text = nil
	return text
}
