// Package metrics samples read-only per-user process snapshots. It never signals
// processes or participates in the PTY data path.
package metrics

import (
	"context"
	"github.com/raywcm/taskdock/internal/task"
	"math"
	"sync"
	"time"
)

type process struct {
	pid, parent, group, foreground int
	command                        string
	identity                       string
	cpu                            float64
	memory                         uint64
}
type Sampler struct {
	mu       sync.Mutex
	previous map[int]process
	at       time.Time
	titles   *agentTitleCache
}

func New() *Sampler { return &Sampler{titles: newAgentTitleCache()} }

func (s *Sampler) titleCache() *agentTitleCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.titles == nil {
		s.titles = newAgentTitleCache()
	}
	return s.titles
}

func (s *Sampler) Sample(ctx context.Context, records []task.Record) map[task.ID]task.Resources {
	result := make(map[task.ID]task.Resources)
	active := false
	for _, r := range records {
		if r.Runtime != nil && r.Health == "online" {
			active = true
			break
		}
	}
	if !active {
		s.mu.Lock()
		s.previous = nil
		s.at = time.Time{}
		s.mu.Unlock()
		return result
	}
	snapshot, err := processes(ctx)
	if err != nil {
		return result
	}
	now := time.Now()
	s.mu.Lock()
	previous := s.previous
	prevAt := s.at
	s.previous = snapshot
	s.at = now
	s.mu.Unlock()

	elapsed := now.Sub(prevAt).Seconds()
	valid := !prevAt.IsZero() && elapsed >= .1 && elapsed <= 15
	children := map[int][]int{}
	for pid, p := range snapshot {
		children[p.parent] = append(children[p.parent], pid)
	}
	fgPIDs := make(map[task.ID][2]int)
	pidList := make([]int, 0, len(records)*2)
	var agentCands []agentCandidate
	hermesInstalled := false
	if hdb := hermesDefaultDB(); hdb != "" {
		if _, ok := statFileStamp(hdb, false); ok {
			hermesInstalled = true
		}
	}
	for _, r := range records {
		if r.Runtime == nil || r.Health != "online" {
			continue
		}
		root, ok := snapshot[r.Runtime.ChildPID]
		if !ok || root.parent != r.Runtime.BrokerPID {
			continue
		}
		oldRoot, knownRoot := previous[root.pid]
		sample := task.Resources{SampledAt: now, CPUAvailable: valid && knownRoot && oldRoot.identity == root.identity}
		// The pane's controlling terminal names its foreground process group.
		// Prefer the group leader; background jobs and their children never name the window.
		sample.ForegroundCommand = root.command
		fgPID := root.pid
		cand := agentCandidate{taskID: r.Spec.ID, record: r, isHermes: specMentionsHermes(r)}
		seen := map[int]bool{}
		pending := []int{root.pid}
		for len(pending) > 0 {
			pid := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if seen[pid] {
				continue
			}
			seen[pid] = true
			p, ok := snapshot[pid]
			if !ok {
				continue
			}
			if p.pid == root.foreground && p.group == root.foreground {
				sample.ForegroundCommand = p.command
				fgPID = p.pid
			}
			if isClaudeCommand(p.command) {
				cand.claudePID = append(cand.claudePID, p.pid)
			} else if isAgyCommand(p.command) || isCodexCommand(p.command) {
				cand.openPIDs = append(cand.openPIDs, p.pid)
			} else if isHermesCommand(p.command) {
				cand.isHermes = true
				cand.openPIDs = append(cand.openPIDs, p.pid)
			} else if hermesInstalled && isPythonCommand(p.command) {
				cand.openPIDs = append(cand.openPIDs, p.pid)
			}
			sample.ProcessCount++
			sample.MemoryBytes += p.memory
			if old, ok := previous[pid]; valid && ok && old.identity == p.identity && p.cpu >= old.cpu {
				sample.CPUPercent += (p.cpu - old.cpu) / elapsed * 100
			}
			pending = append(pending, children[pid]...)
		}
		if math.IsNaN(sample.CPUPercent) || math.IsInf(sample.CPUPercent, 0) {
			sample.CPUAvailable = false
			sample.CPUPercent = 0
		}
		sample.ForegroundPID = fgPID
		result[r.Spec.ID] = sample
		fgPIDs[r.Spec.ID] = [2]int{fgPID, root.pid}
		pidList = append(pidList, fgPID)
		if fgPID != root.pid {
			pidList = append(pidList, root.pid)
		}
		if len(cand.claudePID) > 0 || len(cand.openPIDs) > 0 || cand.isHermes {
			agentCands = append(agentCands, cand)
		}
	}
	if len(pidList) > 0 {
		cwds := processCWDs(ctx, pidList)
		for id, pair := range fgPIDs {
			sample := result[id]
			if dir := cwds[pair[0]]; dir != "" {
				sample.CurrentDir = dir
			} else if dir := cwds[pair[1]]; dir != "" {
				sample.CurrentDir = dir
			}
			result[id] = sample
		}
	}
	if len(agentCands) > 0 {
		titles := s.titleCache()
		for i := range agentCands {
			agentCands[i].cwd = result[agentCands[i].taskID].CurrentDir
		}
		for id, title := range titles.resolveAll(ctx, agentCands) {
			sample := result[id]
			sample.AgentTitle = title
			result[id] = sample
		}
	}
	return result
}
