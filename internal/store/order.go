package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/raywcm/taskdock/internal/task"
)

type sessionOrder struct {
	Version int       `json:"schema_version"`
	IDs     []task.ID `json:"ids"`
}

func (s *JSON) applyOrder(records []task.Record) error {
	var order sessionOrder
	err := readJSON(filepath.Join(s.root, "order.json"), &order)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if order.Version != 1 {
		return errors.New("unsupported session order schema")
	}
	rank := make(map[task.ID]int, len(order.IDs))
	for i, id := range order.IDs {
		if id.Validate() != nil {
			return errors.New("invalid session order ID")
		}
		if _, exists := rank[id]; exists {
			return errors.New("duplicate session order ID")
		}
		rank[id] = i
	}
	sortByRank(records, rank)
	return nil
}

func sortByRank(records []task.Record, rank map[task.ID]int) {
	sort.SliceStable(records, func(i, j int) bool {
		a, aok := rank[records[i].Spec.ID]
		b, bok := rank[records[j].Spec.ID]
		if aok != bok {
			return aok
		}
		return aok && a < b
	})
}

// SaveOrder persists a preferred ID ordering under the catalog lock while
// preserving concurrently created or unlisted tasks in their existing slots
// and pruning deleted IDs.
func (s *JSON) SaveOrder(ctx context.Context, preferred []task.ID) error {
	rank := make(map[task.ID]int, len(preferred))
	for _, id := range preferred {
		if id.Validate() != nil {
			return errors.New("invalid session order ID")
		}
		if _, exists := rank[id]; !exists {
			rank[id] = len(rank)
		}
	}
	release, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	records, _, err := s.listByCreation(ctx)
	if err != nil {
		return err
	}
	// Reordering writes the file, so preserve unreadable or newer formats.
	if err := s.applyOrder(records); err != nil {
		return fmt.Errorf("cannot update order.json: %w", err)
	}
	positions := make([]int, 0, len(records))
	subset := make([]task.Record, 0, len(records))
	for i, r := range records {
		if _, ok := rank[r.Spec.ID]; ok {
			positions = append(positions, i)
			subset = append(subset, r)
		}
	}
	sort.SliceStable(subset, func(i, j int) bool {
		return rank[subset[i].Spec.ID] < rank[subset[j].Spec.ID]
	})
	for k, pos := range positions {
		records[pos] = subset[k]
	}
	order := sessionOrder{Version: 1, IDs: make([]task.ID, len(records))}
	for i, r := range records {
		order.IDs[i] = r.Spec.ID
	}
	return writeJSON(filepath.Join(s.root, "order.json"), order)
}

func splitGroupPrefix(name string) (string, bool) {
	g, sub, ok := strings.Cut(name, "/")
	if !ok || strings.TrimSpace(g) == "" || strings.TrimSpace(sub) == "" {
		return "", false
	}
	return g, true
}

// MoveSlot moves a running session (or an entire group block when groupName is
// non-empty) by one visual slot under the catalog lock against the latest
// on-disk order.json, preserving finished tasks and concurrent moves.
func (s *JSON) MoveSlot(ctx context.Context, targetID task.ID, groupName string, direction int) error {
	if direction != -1 && direction != 1 {
		return errors.New("move direction must be -1 or 1")
	}
	release, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	records, _, err := s.listByCreation(ctx)
	if err != nil {
		return err
	}
	if err := s.applyOrder(records); err != nil {
		return fmt.Errorf("cannot update order.json: %w", err)
	}
	isActive := func(r task.Record) bool {
		return r.Runtime != nil && (r.Runtime.State == task.Running || r.Runtime.State == task.Starting || r.Runtime.State == task.Stopping)
	}
	if groupName == "" {
		idx := -1
		for i, r := range records {
			if r.Spec.ID == targetID {
				idx = i
				break
			}
		}
		if idx < 0 || !isActive(records[idx]) {
			return nil
		}
		if g, grouped := splitGroupPrefix(records[idx].Spec.Name); grouped {
			next := idx + direction
			for next >= 0 && next < len(records) {
				if isActive(records[next]) {
					if ng, ok := splitGroupPrefix(records[next].Spec.Name); ok && ng == g {
						break
					}
				}
				next += direction
			}
			if next < 0 || next >= len(records) {
				return nil
			}
			records[idx], records[next] = records[next], records[idx]
			order := sessionOrder{Version: 1, IDs: make([]task.ID, len(records))}
			for i, r := range records {
				order.IDs[i] = r.Spec.ID
			}
			return writeJSON(filepath.Join(s.root, "order.json"), order)
		}
	}
	type slot struct {
		group   string
		indices []int
	}
	groupSlot := make(map[string]int)
	var slots []slot
	var activePos []int
	mySlot := -1
	for i, r := range records {
		if !isActive(r) {
			continue
		}
		activePos = append(activePos, i)
		if g, ok := splitGroupPrefix(r.Spec.Name); ok {
			if si, exists := groupSlot[g]; exists {
				slots[si].indices = append(slots[si].indices, i)
			} else {
				si = len(slots)
				groupSlot[g] = si
				if groupName != "" && g == groupName {
					mySlot = si
				}
				slots = append(slots, slot{group: g, indices: []int{i}})
			}
			continue
		}
		if groupName == "" && r.Spec.ID == targetID {
			mySlot = len(slots)
		}
		slots = append(slots, slot{indices: []int{i}})
	}
	targetSlot := mySlot + direction
	if mySlot < 0 || targetSlot < 0 || targetSlot >= len(slots) {
		return nil
	}
	slots[mySlot], slots[targetSlot] = slots[targetSlot], slots[mySlot]
	reorderedActive := make([]task.Record, 0, len(activePos))
	for _, sl := range slots {
		for _, ti := range sl.indices {
			reorderedActive = append(reorderedActive, records[ti])
		}
	}
	for k, pos := range activePos {
		records[pos] = reorderedActive[k]
	}
	order := sessionOrder{Version: 1, IDs: make([]task.ID, len(records))}
	for i, r := range records {
		order.IDs[i] = r.Spec.ID
	}
	return writeJSON(filepath.Join(s.root, "order.json"), order)
}

// Move re-reads under the catalog lock so simultaneous frontends cannot
// overwrite one another's order with a stale list. Deleted IDs are pruned.
func (s *JSON) Move(ctx context.Context, id task.ID, direction int) error {
	if direction != -1 && direction != 1 {
		return errors.New("move direction must be -1 or 1")
	}
	release, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	records, _, err := s.listByCreation(ctx)
	if err != nil {
		return err
	}
	// Reordering writes the file, so preserve unreadable or newer formats.
	if err := s.applyOrder(records); err != nil {
		return fmt.Errorf("cannot update order.json: %w", err)
	}
	index := -1
	for i, r := range records {
		if r.Spec.ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return os.ErrNotExist
	}
	stopped := func(r task.Record) bool {
		return r.Runtime == nil || r.Runtime.State == task.Exited || r.Runtime.State == task.Failed
	}
	next := index + direction
	for next >= 0 && next < len(records) && stopped(records[next]) != stopped(records[index]) {
		next += direction
	}
	if next < 0 || next >= len(records) {
		return nil
	}
	records[index], records[next] = records[next], records[index]
	order := sessionOrder{Version: 1, IDs: make([]task.ID, len(records))}
	for i, r := range records {
		order.IDs[i] = r.Spec.ID
	}
	return writeJSON(filepath.Join(s.root, "order.json"), order)
}
