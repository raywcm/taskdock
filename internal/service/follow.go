package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
	"unicode/utf8"
)

func (m *Manager) FollowLogs(ctx context.Context, ref string, raw bool, tail int, w io.Writer) error {
	return m.followLogs(ctx, ref, raw, tail, false, 0, w)
}

func (m *Manager) FollowLogsLines(ctx context.Context, ref string, raw bool, tail, lines int, w io.Writer) error {
	if lines < 0 {
		return &Error{Code: CodeInvalidRequest, Message: "lines must be non-negative"}
	}
	return m.followLogs(ctx, ref, raw, tail, true, lines, w)
}

func (m *Manager) followLogs(ctx context.Context, ref string, raw bool, tail int, useLines bool, lines int, w io.Writer) error {
	if tail < 0 {
		return &Error{Code: CodeInvalidRequest, Message: "tail must be non-negative"}
	}
	r, err := m.Resolve(ctx, ref)
	if err != nil {
		return err
	}
	path, err := m.Store.Path(r.Spec.ID, "output.log")
	if err != nil {
		return err
	}
	var file *os.File
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	var filter logFilter
	write := func(data []byte) error {
		if !raw {
			data = filter.clean(data)
		}
		if len(data) == 0 {
			return nil
		}
		n, err := w.Write(data)
		if err == nil && n != len(data) {
			return io.ErrShortWrite
		}
		return err
	}
	buf := make([]byte, 32*1024)
	drain := func() error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := file.Read(buf)
			if e := write(buf[:n]); e != nil {
				return e
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	first, finished := true, false
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if file == nil {
			var info os.FileInfo
			file, info, err = openLogSnapshot(path)
			if err != nil {
				return err
			}
			if first {
				readTail := int64(tail)
				var seed *logFilter
				switch {
				case useLines && lines == 0:
					// Sync the text parser state at EOF without printing history.
					readTail = logTailContextBytes
				case useLines:
					readTail = 0
				case !raw && tail > 0:
					seed = &filter
				}
				data, cut, err := readOpenedLogTail(path, readTail, file, info, seed)
				if errors.Is(err, errLogRotated) {
					if file != nil {
						file.Close()
						file = nil
					}
					filter.reset()
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(2 * time.Millisecond):
					}
					continue
				}
				if err != nil {
					return err
				}
				if !useLines && !raw && cut && filter.parser == nil {
					for len(data) > 0 && !utf8.RuneStart(data[0]) {
						data = data[1:]
					}
				}
				if useLines {
					if lines > 0 {
						if !raw {
							data = filter.clean(data)
						}
						data = tailLinesBytes(data, lines)
						if len(data) > 0 {
							n, err := w.Write(data)
							if err != nil {
								return err
							}
							if n != len(data) {
								return io.ErrShortWrite
							}
						}
					} else if !raw {
						filter.clean(data)
					}
				} else if err := write(data); err != nil {
					return err
				}
				if file != nil {
					if _, err := file.Seek(info.Size(), io.SeekStart); err != nil {
						return err
					}
				}
				first = file == nil && len(data) == 0
			}
		}
		if file != nil {
			if err := drain(); err != nil {
				return err
			}
			opened, err := file.Stat()
			if err != nil {
				return err
			}
			next, err := nextLogGeneration(path, opened)
			if err != nil {
				return err
			}
			if next != nil {
				// The producer closes the old file before renaming it. Drain
				// anything appended since EOF before switching descriptors.
				if err := drain(); err != nil {
					next.Close()
					return err
				}
				file.Close()
				file = next
				continue
			}
		}
		if finished {
			return nil
		}
		latest, err := m.Store.Load(ctx, r.Spec.ID)
		if err != nil {
			return err
		}
		observed := m.Observe(ctx, latest)
		if observed.Runtime != nil && observed.Runtime.State.Finished() {
			finished = true
			continue
		}
		if observed.Health == "unreachable" {
			return errors.New("broker unreachable; follow stopped")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// nextLogGeneration returns the immediate retained successor of opened across
// all archived generations (.3 -> .2 -> .1 -> current), never discarding an
// already-opened predecessor FD if another rotation occurs mid-inspection.
func nextLogGeneration(path string, opened os.FileInfo) (*os.File, error) {
	currentInfo, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if os.SameFile(opened, currentInfo) {
		return nil, nil
	}

	type gen struct {
		file *os.File
		info os.FileInfo
	}
	// Open newest to oldest: index 0 = current, 1 = .1, ..., logMaxArchived = .3.
	gens := make([]gen, 0, logMaxArchived+1)
	closeAllExcept := func(keep *os.File) {
		for _, g := range gens {
			if g.file != keep {
				g.file.Close()
			}
		}
	}
	curFile, curSnap, err := openLogSnapshot(path)
	if err != nil || curFile == nil {
		return nil, err
	}
	gens = append(gens, gen{file: curFile, info: curSnap})
	for i := 1; i <= logMaxArchived; i++ {
		f, info, err := openLogSnapshot(fmt.Sprintf("%s.%d", path, i))
		if err != nil {
			if isUnsafeLog(err) {
				warnUnsafeLog(err)
				continue
			}
			closeAllExcept(nil)
			return nil, err
		}
		if f == nil {
			break
		}
		dup := false
		for _, prev := range gens {
			if os.SameFile(info, prev.info) {
				dup = true
				break
			}
		}
		if dup {
			f.Close()
			continue
		}
		gens = append(gens, gen{file: f, info: info})
	}
	// If opened is still present at index idx > 0, its immediate successor is idx-1.
	for idx := 1; idx < len(gens); idx++ {
		if os.SameFile(opened, gens[idx].info) {
			chosen := gens[idx-1].file
			closeAllExcept(chosen)
			return chosen, nil
		}
	}
	// If opened is current (rotated/recreated into same inode), nothing new.
	if os.SameFile(opened, gens[0].info) {
		closeAllExcept(nil)
		return nil, nil
	}
	// Otherwise opened fell off the oldest archived slot; resume from the oldest
	// retained generation so we deliver every byte still on disk.
	chosen := gens[len(gens)-1].file
	closeAllExcept(chosen)
	return chosen, nil
}
