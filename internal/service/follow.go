package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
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
	var offset int64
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
			if n > 0 {
				offset += int64(n)
				if e := write(buf[:n]); e != nil {
					return e
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	// In-place truncation keeps the same inode, so the old descriptor offset
	// would skip the rewritten content forever. Reset parser state too.
	truncated := func() (bool, error) {
		info, err := file.Stat()
		if err != nil {
			return false, err
		}
		if info.Size() >= offset {
			return false, nil
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		offset = 0
		filter.reset()
		return true, nil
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
			offset = 0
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
					offset = info.Size()
				}
				first = file == nil && len(data) == 0
			}
		}
		if file != nil {
			wasTruncated, err := truncated()
			if err != nil {
				return err
			}
			if wasTruncated {
				continue
			}
			if err := drain(); err != nil {
				return err
			}
			wasTruncated, err = truncated()
			if err != nil {
				return err
			}
			if wasTruncated {
				continue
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
				offset = 0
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
		file  *os.File
		info  os.FileInfo
		level int
	}
	// Open newest to oldest: level 0 = current, 1 = .1, ..., logMaxArchived = .3.
	gens := make([]gen, 0, logMaxArchived+1)
	closeAllExcept := func(keep *os.File) {
		for _, g := range gens {
			if g.file != keep {
				g.file.Close()
			}
		}
	}
	curFile, curSnap, err := openLogSnapshot(path)
	if err != nil {
		if !skippableLogReadError(err) {
			return nil, err
		}
		warnUnsafeLog(err)
	} else if curFile != nil {
		gens = append(gens, gen{file: curFile, info: curSnap, level: 0})
	}
	openedLevel := -1
	for i := 1; i <= logMaxArchived; i++ {
		archive := fmt.Sprintf("%s.%d", path, i)
		f, info, err := openLogSnapshot(archive)
		if err != nil {
			if !skippableLogReadError(err) {
				closeAllExcept(nil)
				return nil, err
			}
			warnUnsafeLog(err)
			// The opened FD may itself be this unreadable generation; stat it
			// so rotation can still advance to the next readable file.
			if st, statErr := os.Lstat(archive); statErr == nil && os.SameFile(opened, st) {
				openedLevel = i
			}
			continue
		}
		if f == nil {
			// Rotations are not atomic; keep scanning older retained slots.
			continue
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
		gens = append(gens, gen{file: f, info: info, level: i})
		if os.SameFile(opened, info) {
			openedLevel = i
		}
	}
	if openedLevel > 0 {
		// Advance to the closest readable generation newer than opened.
		chosen := (*gen)(nil)
		for i := range gens {
			if gens[i].level < openedLevel && (chosen == nil || gens[i].level > chosen.level) {
				chosen = &gens[i]
			}
		}
		if chosen == nil {
			closeAllExcept(nil)
			return nil, nil
		}
		closeAllExcept(chosen.file)
		return chosen.file, nil
	}
	for _, g := range gens {
		if os.SameFile(opened, g.info) {
			if g.level == 0 {
				closeAllExcept(nil)
				return nil, nil
			}
		}
	}
	// A linked file that is neither current nor a retained archive was moved
	// externally; the active producer may still hold its original descriptor.
	if logFileLinked(opened) {
		closeAllExcept(nil)
		return nil, nil
	}
	// An unlinked FD could be an old current whose path was replaced externally,
	// or a generation that fell off the oldest retained slot. A successor of the
	// former is newer than every archive; resume from the path's current file.
	// For the latter, resume from the oldest retained generation instead so
	// still-retained bytes are not skipped.
	if len(gens) == 0 {
		return nil, nil
	}
	chosen := gens[len(gens)-1].file
	if len(gens) == 1 || opened.ModTime().After(gens[1].info.ModTime()) {
		chosen = gens[0].file
	}
	closeAllExcept(chosen)
	return chosen, nil
}

func logFileLinked(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink > 0
}
