package tui

import (
	"strings"

	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

const tmuxIDPrefix = "tmux:"

func isTmuxID(id task.ID) bool {
	return strings.HasPrefix(string(id), tmuxIDPrefix)
}

func isTmuxRecord(r task.Record) bool {
	return isTmuxID(r.Spec.ID)
}

func tmuxRecordName(r task.Record) string {
	return strings.TrimPrefix(string(r.Spec.ID), tmuxIDPrefix)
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
	if s.Command != "" {
		res = &task.Resources{ForegroundCommand: s.Command}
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
