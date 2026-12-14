package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/vtscreen"
)

// SubscribePreview streams live, read-only rendered lines for a running task.
// Newer brokers push coalesced shadow-screen frames directly over Mode="preview".
// Existing pre-upgrade brokers transparently use a read-only attachment fed
// through a local vtscreen emulator so TUI apps and live spinners render cleanly
// without resizing the task PTY or taking input control.
func (m *Manager) SubscribePreview(ctx context.Context, r task.Record, rows int) (<-chan protocol.PreviewMessage, error) {
	if r.Runtime == nil {
		return nil, errors.New("task has not started")
	}
	rows = min(200, max(1, rows))
	session, err := ipc.ConnectPreview(ctx, m.Store.Root(), *r.Runtime, rows)
	if err != nil {
		var remote *ipc.RemoteError
		if errors.As(err, &remote) && remote.Code == "invalid_request" {
			return m.subscribeLegacyPreview(ctx, r, rows)
		}
		return nil, err
	}
	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		defer session.Close()
		stop := context.AfterFunc(ctx, func() { _ = session.Close() })
		defer stop()
		for {
			frame, err := protocol.Read(session.Conn)
			if err != nil {
				return
			}
			switch frame.Kind {
			case protocol.Preview:
				var msg protocol.PreviewMessage
				if ipc.Decode(frame.Payload, &msg) != nil {
					continue
				}
				publishLatest(out, msg)
			case protocol.Exit, protocol.Error:
				return
			}
		}
	}()
	return out, nil
}

func (m *Manager) subscribeLegacyPreview(ctx context.Context, r task.Record, maxLines int) (<-chan protocol.PreviewMessage, error) {
	dummySize := task.Size{Rows: 24, Cols: 80}
	if r.Spec.Size.Validate() == nil {
		dummySize = r.Spec.Size
	}
	session, err := ipc.ConnectAttachmentWithOptions(ctx, m.Store.Root(), *r.Runtime, &dummySize, protocol.AttachReadOnly, ipc.AttachRequest{
		BurstLimitBytes:  64 * 1024,
		ReplayLimitBytes: 64 * 1024,
		Preview:          true,
	})
	if err != nil {
		var remote *ipc.RemoteError
		if errors.As(err, &remote) && remote.Code == "unsupported_attach_mode" {
			return m.subscribeRawLogPreview(ctx, r, maxLines), nil
		}
		return nil, err
	}

	cols, termRows := 80, 24
	if session.Welcome.Size != nil && session.Welcome.Size.Validate() == nil {
		cols = int(session.Welcome.Size.Cols)
		termRows = int(session.Welcome.Size.Rows)
	} else if r.Spec.Size.Validate() == nil {
		cols = int(r.Spec.Size.Cols)
		termRows = int(r.Spec.Size.Rows)
	}

	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		defer session.Close()
		stop := context.AfterFunc(ctx, func() { _ = session.Close() })
		defer stop()

		var sb []vtscreen.ScrollbackLine
		maxScroll := max(200, maxLines*2)
		term := vtscreen.NewTerminal(cols, termRows,
			func(line vtscreen.ScrollbackLine) {
				sb = append(sb, line)
				if len(sb) > maxScroll {
					sb = append(sb[:0], sb[len(sb)-maxScroll:]...)
				}
			},
			func() { sb = sb[:0] },
			func() {
				if len(sb) > 0 {
					sb[len(sb)-1].Wrapped = false
				}
			},
		)

		type frameEvent struct {
			frame protocol.Frame
			err   error
		}
		frames := make(chan frameEvent, 16)
		done := make(chan struct{})
		defer close(done)
		go func() {
			defer close(frames)
			for {
				frame, readErr := protocol.Read(session.Conn)
				select {
				case frames <- frameEvent{frame: frame, err: readErr}:
				case <-done:
					return
				case <-ctx.Done():
					return
				}
				if readErr != nil {
					return
				}
			}
		}()

		var lastEncoded []byte
		emit := func() {
			msg := renderVTPreview(term, sb, maxLines)
			encoded, err := json.Marshal(msg)
			if err != nil || bytes.Equal(encoded, lastEncoded) {
				return
			}
			lastEncoded = encoded
			publishLatest(out, msg)
		}

		const coalesce = 100 * time.Millisecond
		var timer *time.Timer
		var timerC <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		schedule := func() {
			if timerC == nil {
				if timer == nil {
					timer = time.NewTimer(coalesce)
				} else {
					timer.Reset(coalesce)
				}
				timerC = timer.C
			}
		}

		needSnapshot := session.Welcome.SnapshotBytes
		var seenBytes uint64
		emittedInitial := false

		// If the session is idle with no initial snapshot, emit an initial empty
		// frame shortly so the UI doesn't stay stuck on "Connecting preview…".
		if needSnapshot == 0 {
			schedule()
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-timerC:
				timerC = nil
				emittedInitial = true
				emit()
			case ev, ok := <-frames:
				if !ok || ev.err != nil {
					if !emittedInitial {
						emit()
					}
					return
				}
				switch ev.frame.Kind {
				case protocol.Output, protocol.Expand:
					if len(ev.frame.Payload) > 0 {
						term.Write(ev.frame.Payload)
						seenBytes += uint64(len(ev.frame.Payload))
						if !emittedInitial && needSnapshot > 0 && seenBytes >= needSnapshot {
							emittedInitial = true
							if timer != nil {
								timer.Stop()
								timerC = nil
							}
							emit()
						} else {
							schedule()
						}
					}
				case protocol.Notice:
					var notice protocol.NoticeMessage
					if ipc.Decode(ev.frame.Payload, &notice) == nil && notice.Size != nil && notice.Size.Validate() == nil {
						term.Resize(int(notice.Size.Cols), int(notice.Size.Rows))
						schedule()
					}
				case protocol.Exit, protocol.Error:
					emit()
					return
				}
			}
		}
	}()
	return out, nil
}

func (m *Manager) subscribeRawLogPreview(ctx context.Context, r task.Record, maxLines int) <-chan protocol.PreviewMessage {
	cols, termRows := 80, 24
	if r.Spec.Size.Validate() == nil {
		cols = int(r.Spec.Size.Cols)
		termRows = int(r.Spec.Size.Rows)
	}
	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		var last []byte
		hasLast := false
		emit := func() {
			data, err := m.Logs(ctx, string(r.Spec.ID), true, 32*1024)
			if err != nil {
				return
			}
			if hasLast && bytes.Equal(data, last) {
				return
			}
			hasLast = true
			last = append(last[:0], data...)
			var sb []vtscreen.ScrollbackLine
			maxScroll := max(200, maxLines*2)
			term := vtscreen.NewTerminal(cols, termRows,
				func(line vtscreen.ScrollbackLine) {
					sb = append(sb, line)
					if len(sb) > maxScroll {
						sb = append(sb[:0], sb[len(sb)-maxScroll:]...)
					}
				},
				func() { sb = sb[:0] },
				nil,
			)
			term.Write(data)
			publishLatest(out, renderVTPreview(term, sb, maxLines))
		}
		emit()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				emit()
			}
		}
	}()
	return out
}

func renderVTPreview(term *vtscreen.Terminal, sb []vtscreen.ScrollbackLine, maxLines int) protocol.PreviewMessage {
	width := term.Width()
	height := term.Height()
	alt := term.IsAltScreen()
	msg := protocol.PreviewMessage{
		AltScreen: alt,
		Cols:      width,
		Rows:      height,
	}
	if alt {
		raw := make([]string, height)
		end := -1
		for y := 0; y < height; y++ {
			if row, ok := term.RenderRowTrimmed(y); ok {
				raw[y] = row
				end = y
			}
		}
		if end >= 0 {
			start := max(0, end+1-maxLines)
			msg.Lines = raw[start : end+1]
		}
		return msg
	}
	rows := make([]vtscreen.RenderedRow, height)
	lastRow := -1
	for y := 0; y < height; y++ {
		row := term.RenderMainRow(y)
		rows[y] = row
		if row.Width > 0 {
			lastRow = y
		}
	}
	_, posY := term.CursorPosition()
	curY := min(max(0, posY), max(0, height-1))
	if lastRow < 0 && curY == 0 && len(sb) == 0 {
		return msg
	}
	endRow := max(lastRow, curY)
	viewCount := endRow + 1
	if viewCount >= maxLines {
		start := viewCount - maxLines
		lines := make([]string, 0, maxLines)
		for y := start; y <= endRow; y++ {
			lines = append(lines, rows[y].Text)
		}
		msg.Lines = lines
		return msg
	}
	need := maxLines - viewCount
	sbStart := max(0, len(sb)-need)
	lines := make([]string, 0, len(sb)-sbStart+viewCount)
	for _, line := range sb[sbStart:] {
		lines = append(lines, line.Text)
	}
	for y := 0; y <= endRow; y++ {
		lines = append(lines, rows[y].Text)
	}
	msg.Lines = lines
	return msg
}

func publishLatest(ch chan protocol.PreviewMessage, msg protocol.PreviewMessage) {
	select {
	case ch <- msg:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- msg:
		default:
		}
	}
}
