package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	tmuxIDPrefix  = "tmux:"
	groupIDPrefix = "group:"

	entryTask        = "task"
	entryGroup       = "group"
	entryTmuxSession = "tmux-session"
	entryTmuxWindow  = "tmux-window"
)

type sessionEntry struct {
	kind        string
	id          task.ID
	record      task.Record
	label       string
	indent      string
	tmuxTarget  string
	tmuxRename  string
	hasChildren bool
	collapsed   bool
	childCount  int
}

func isTmuxID(id task.ID) bool {
	return strings.HasPrefix(string(id), tmuxIDPrefix)
}

func isGroupID(id task.ID) bool {
	return strings.HasPrefix(string(id), groupIDPrefix)
}

func isTmuxRecord(r task.Record) bool {
	return isTmuxID(r.Spec.ID)
}

func tmuxRecordName(r task.Record) string {
	return strings.TrimPrefix(string(r.Spec.ID), tmuxIDPrefix)
}

func splitSessionGroup(name string) (group, sub string, ok bool) {
	before, after, found := strings.Cut(name, "/")
	if !found || strings.TrimSpace(before) == "" || strings.TrimSpace(after) == "" {
		return "", "", false
	}
	return before, after, true
}

// isGroupHeader reports whether an entry is a collapsible group header
// (either a TaskDock group or a multi-window tmux session header).
func isGroupHeader(e sessionEntry) bool {
	return e.kind == entryGroup || (e.kind == entryTmuxSession && e.hasChildren)
}

// groupMembers returns all visible child sessions belonging to a group header,
// regardless of whether the group is currently expanded or collapsed.
func (m model) groupMembers(e sessionEntry) []sessionEntry {
	switch e.kind {
	case entryGroup:
		var members []sessionEntry
		for _, r := range m.tasks {
			if !m.visibleRunning(r) {
				continue
			}
			if g, sub, ok := splitSessionGroup(r.Spec.Name); ok && g == e.label {
				members = append(members, sessionEntry{
					kind:   entryTask,
					id:     r.Spec.ID,
					record: r,
					label:  sessionDisplayName(r, sub),
				})
			}
		}
		return members
	case entryTmuxSession:
		if !e.hasChildren {
			return nil
		}
		for _, s := range m.tmuxSessions {
			if s.Name != e.tmuxTarget {
				continue
			}
			var members []sessionEntry
			for _, w := range s.WindowList {
				wid := task.ID(fmt.Sprintf("%s%s:%d", tmuxIDPrefix, s.Name, w.Index))
				if m.isStopping(wid) || m.isOptimisticallyStopped(wid) {
					continue
				}
				wRec := tmuxWindowToRecord(s, w)
				members = append(members, sessionEntry{
					kind:       entryTmuxWindow,
					id:         wRec.Spec.ID,
					record:     wRec,
					label:      wRec.Spec.Name,
					tmuxTarget: fmt.Sprintf("%s:%d", s.Name, w.Index),
					tmuxRename: w.Name,
				})
			}
			return members
		}
	}
	return nil
}

func tmuxToRecord(s service.TmuxSession) task.Record {
	cmd := []string{"tmux"}
	if s.Command != "" {
		cmd = []string{s.Command}
	}
	rt := &task.Runtime{
		SchemaVersion: 1,
		TaskID:        task.ID(tmuxIDPrefix + s.Name),
		State:         task.Running,
	}
	if !s.CreatedAt.IsZero() {
		started := s.CreatedAt
		rt.StartedAt = &started
	}
	if !s.ActivityAt.IsZero() {
		act := s.ActivityAt
		rt.LastOutputAt = &act
	}
	var res *task.Resources
	if s.Command != "" || s.AgentTitle != "" {
		res = &task.Resources{ForegroundCommand: s.Command, AgentTitle: s.AgentTitle}
	}
	return task.Record{
		Spec: task.Spec{
			SchemaVersion: 1,
			ID:            task.ID(tmuxIDPrefix + s.Name),
			Name:          s.Name,
			Command:       cmd,
			Dir:           s.Dir,
			CreatedAt:     s.CreatedAt,
		},
		Runtime:   rt,
		Health:    "tmux",
		Resources: res,
	}
}

func tmuxWindowToRecord(s service.TmuxSession, w service.TmuxWindow) task.Record {
	target := s.Name + ":" + strconv.Itoa(w.Index)
	cmd := []string{"tmux"}
	if w.Command != "" {
		cmd = []string{w.Command}
	}
	rt := &task.Runtime{
		SchemaVersion: 1,
		TaskID:        task.ID(tmuxIDPrefix + target),
		State:         task.Running,
	}
	if !s.CreatedAt.IsZero() {
		started := s.CreatedAt
		rt.StartedAt = &started
	}
	if !w.ActivityAt.IsZero() {
		act := w.ActivityAt
		rt.LastOutputAt = &act
	}
	var res *task.Resources
	if w.Command != "" || w.AgentTitle != "" {
		res = &task.Resources{ForegroundCommand: w.Command, AgentTitle: w.AgentTitle}
	}
	name := formatDisplayTitle(fmt.Sprintf("%d:%s", w.Index, w.Name), w.AgentTitle)
	return task.Record{
		Spec: task.Spec{
			SchemaVersion: 1,
			ID:            task.ID(tmuxIDPrefix + target),
			Name:          name,
			Command:       cmd,
			Dir:           w.Dir,
			CreatedAt:     s.CreatedAt,
		},
		Runtime:   rt,
		Health:    "tmux",
		Resources: res,
	}
}

func (m model) sessionEntries() []sessionEntry {
	var out []sessionEntry

	// 1. TaskDock running sessions (grouped by "<group>/<name>" prefix, flat otherwise).
	type groupBucket struct {
		name    string
		members []task.Record
	}
	groupMap := make(map[string]*groupBucket)
	type slot struct {
		group *groupBucket
		task  *task.Record
	}
	var slots []slot
	for i := range m.tasks {
		r := m.tasks[i]
		if !m.visibleRunning(r) {
			continue
		}
		if g, _, ok := splitSessionGroup(r.Spec.Name); ok {
			b, exists := groupMap[g]
			if !exists {
				b = &groupBucket{name: g}
				groupMap[g] = b
				slots = append(slots, slot{group: b})
			}
			b.members = append(b.members, r)
			continue
		}
		rCopy := r
		slots = append(slots, slot{task: &rCopy})
	}
	for _, sl := range slots {
		if sl.task != nil {
			r := *sl.task
			out = append(out, sessionEntry{
				kind:   entryTask,
				id:     r.Spec.ID,
				record: r,
				label:  sessionDisplayName(r, r.Spec.Name),
			})
			continue
		}
		g := sl.group
		gid := task.ID(groupIDPrefix + g.name)
		collapsed := m.collapsed[gid]
		var sumRes *task.Resources
		var hasCPU bool
		for _, member := range g.members {
			if member.Resources != nil {
				if sumRes == nil {
					sumRes = &task.Resources{}
				}
				sumRes.MemoryBytes += member.Resources.MemoryBytes
				if member.Resources.CPUAvailable {
					sumRes.CPUPercent += member.Resources.CPUPercent
					hasCPU = true
				}
			}
		}
		if sumRes != nil {
			sumRes.CPUAvailable = hasCPU
		}
		headerRec := task.Record{
			Spec:      task.Spec{ID: gid, Name: g.name},
			Resources: sumRes,
		}
		out = append(out, sessionEntry{
			kind:        entryGroup,
			id:          gid,
			record:      headerRec,
			label:       g.name,
			hasChildren: true,
			collapsed:   collapsed,
			childCount:  len(g.members),
		})
		if !collapsed {
			for i, member := range g.members {
				_, sub, _ := splitSessionGroup(member.Spec.Name)
				indent := "  ├─ "
				if i == len(g.members)-1 {
					indent = "  └─ "
				}
				out = append(out, sessionEntry{
					kind:   entryTask,
					id:     member.Spec.ID,
					record: member,
					label:  sessionDisplayName(member, sub),
					indent: indent,
				})
			}
		}
	}

	// 2. Live tmux sessions (single-window flat; multi-window expandable tree).
	if m.settings.ShowTmux {
		for _, s := range m.tmuxSessions {
			sid := task.ID(tmuxIDPrefix + s.Name)
			if m.isStopping(sid) || m.isOptimisticallyStopped(sid) {
				continue
			}
			var visibleWins []service.TmuxWindow
			for _, w := range s.WindowList {
				wid := task.ID(fmt.Sprintf("%s%s:%d", tmuxIDPrefix, s.Name, w.Index))
				if !m.isStopping(wid) && !m.isOptimisticallyStopped(wid) {
					visibleWins = append(visibleWins, w)
				}
			}
			sRec := tmuxToRecord(s)
			if len(visibleWins) <= 1 {
				out = append(out, sessionEntry{
					kind:       entryTmuxSession,
					id:         sid,
					record:     sRec,
					label:      sessionDisplayName(sRec, s.Name),
					tmuxTarget: s.Name,
					tmuxRename: s.Name,
				})
				continue
			}
			collapsed := m.collapsed[sid]
			out = append(out, sessionEntry{
				kind:        entryTmuxSession,
				id:          sid,
				record:      sRec,
				label:       s.Name,
				tmuxTarget:  s.Name,
				tmuxRename:  s.Name,
				hasChildren: true,
				collapsed:   collapsed,
				childCount:  len(visibleWins),
			})
			if !collapsed {
				for i, w := range visibleWins {
					indent := "  ├─ "
					if i == len(visibleWins)-1 {
						indent = "  └─ "
					}
					wRec := tmuxWindowToRecord(s, w)
					target := fmt.Sprintf("%s:%d", s.Name, w.Index)
					out = append(out, sessionEntry{
						kind:       entryTmuxWindow,
						id:         wRec.Spec.ID,
						record:     wRec,
						label:      wRec.Spec.Name,
						indent:     indent,
						tmuxTarget: target,
						tmuxRename: w.Name,
					})
				}
			}
		}
	}

	return out
}

func (m model) leafSessionCount() int {
	n := 0
	for _, r := range m.tasks {
		if m.visibleRunning(r) {
			n++
		}
	}
	if m.settings.ShowTmux {
		for _, s := range m.tmuxSessions {
			sid := task.ID(tmuxIDPrefix + s.Name)
			if !m.isStopping(sid) && !m.isOptimisticallyStopped(sid) {
				n++
			}
		}
	}
	return n
}

func (m model) currentEntry() (sessionEntry, bool) {
	if !m.isTaskTab(m.tab) {
		return sessionEntry{}, false
	}
	entries := m.sessionEntries()
	i := m.cursors[tabRunning]
	if i < 0 || i >= len(entries) {
		return sessionEntry{}, false
	}
	return entries[i], true
}

func refreshedEntryCursor(entries []sessionEntry, id task.ID, cursor int) int {
	for i, e := range entries {
		if e.id == id {
			return i
		}
	}
	return min(cursor, max(0, len(entries)-1))
}

// searchEntries returns all searchable leaf sessions (TaskDock tasks + tmux
// sessions and individual tmux windows) regardless of group collapse state.
func (m model) searchEntries() []sessionEntry {
	var all []sessionEntry
	for _, r := range m.tasks {
		if !m.visibleRunning(r) {
			continue
		}
		all = append(all, sessionEntry{
			kind:   entryTask,
			id:     r.Spec.ID,
			record: r,
			label:  sessionDisplayName(r, r.Spec.Name),
		})
	}
	if m.settings.ShowTmux {
		for _, s := range m.tmuxSessions {
			sid := task.ID(tmuxIDPrefix + s.Name)
			if m.isStopping(sid) || m.isOptimisticallyStopped(sid) {
				continue
			}
			var visibleWins []service.TmuxWindow
			for _, w := range s.WindowList {
				wid := task.ID(fmt.Sprintf("%s%s:%d", tmuxIDPrefix, s.Name, w.Index))
				if !m.isStopping(wid) && !m.isOptimisticallyStopped(wid) {
					visibleWins = append(visibleWins, w)
				}
			}
			if len(visibleWins) <= 1 {
				sRec := tmuxToRecord(s)
				all = append(all, sessionEntry{
					kind:       entryTmuxSession,
					id:         sid,
					record:     sRec,
					label:      sessionDisplayName(sRec, s.Name),
					tmuxTarget: s.Name,
					tmuxRename: s.Name,
				})
				continue
			}
			for _, w := range visibleWins {
				wRec := tmuxWindowToRecord(s, w)
				all = append(all, sessionEntry{
					kind:       entryTmuxWindow,
					id:         wRec.Spec.ID,
					record:     wRec,
					label:      formatDisplayTitle(fmt.Sprintf("%s/%d:%s", s.Name, w.Index, w.Name), w.AgentTitle),
					tmuxTarget: fmt.Sprintf("%s:%d", s.Name, w.Index),
					tmuxRename: w.Name,
				})
			}
		}
	}
	return all
}
