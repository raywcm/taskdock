package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/raywcm/taskdock/internal/task"
)

// UIState persists lightweight TUI preferences (such as collapsed group IDs)
// across restarts in ui.json next to order.json.
type UIState struct {
	Version   int      `json:"schema_version"`
	Collapsed []string `json:"collapsed,omitempty"`
}

func (u UIState) CollapsedMap() map[task.ID]bool {
	if len(u.Collapsed) == 0 {
		return nil
	}
	out := make(map[task.ID]bool, len(u.Collapsed))
	for _, raw := range u.Collapsed {
		if raw != "" {
			out[task.ID(raw)] = true
		}
	}
	return out
}

func (s *JSON) LoadUIState() (UIState, error) {
	var st UIState
	err := readJSON(filepath.Join(s.root, "ui.json"), &st)
	if errors.Is(err, os.ErrNotExist) {
		return UIState{Version: 1}, nil
	}
	if err != nil {
		return UIState{Version: 1}, err
	}
	if st.Version != 1 {
		return UIState{Version: 1}, errors.New("unsupported ui state schema")
	}
	return st, nil
}

func (s *JSON) SaveUIState(ctx context.Context, collapsed map[task.ID]bool) error {
	ids := make([]string, 0, len(collapsed))
	for id, v := range collapsed {
		if v && strings.TrimSpace(string(id)) != "" {
			ids = append(ids, string(id))
		}
	}
	slices.Sort(ids)
	release, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeJSON(filepath.Join(s.root, "ui.json"), UIState{
		Version:   1,
		Collapsed: ids,
	})
}

// MergeUIState applies only the caller's explicit collapse/expand deltas onto
// the latest ui.json under the catalog lock so concurrent TUI instances do not
// clobber each other's collapsed groups. Optional keep(id) prunes dead entries.
func (s *JSON) MergeUIState(ctx context.Context, changes map[task.ID]bool, keep func(task.ID) bool) error {
	if len(changes) == 0 && keep == nil {
		return nil
	}
	release, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := s.LoadUIState()
	if err != nil {
		current = UIState{Version: 1}
	}
	merged := current.CollapsedMap()
	if merged == nil {
		merged = make(map[task.ID]bool, len(changes))
	}
	for id, v := range changes {
		if strings.TrimSpace(string(id)) == "" {
			continue
		}
		if v {
			merged[id] = true
		} else {
			delete(merged, id)
		}
	}
	ids := make([]string, 0, len(merged))
	for id, v := range merged {
		if !v {
			continue
		}
		if keep != nil && !changes[id] && !keep(id) {
			continue
		}
		ids = append(ids, string(id))
	}
	slices.Sort(ids)
	return writeJSON(filepath.Join(s.root, "ui.json"), UIState{
		Version:   1,
		Collapsed: ids,
	})
}
