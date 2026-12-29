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
	pid, parent, group, session, foreground int
	command                                 string
	identity                                string
	cpu                                     float64
	memory                                  uint64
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

func anchorsProcess(p process, session, group int) bool {
	return (session > 1 && p.session == session) || (group > 1 && p.group == group)
}

// taskProcesses collects a task's process tree plus same-session/process-group
// members that were reparented to init after their intermediate parent exited.
func taskProcesses(snapshot map[int]process, children map[int][]int, childPID, brokerPID int) (map[int]process, process, bool) {
	selected := make(map[int]process)
	root, ok := snapshot[childPID]
	if ok {
		if root.parent != brokerPID {
			return nil, process{}, false
		}
		selected[root.pid] = root
		pending := []int{root.pid}
		for len(pending) > 0 {
			pid := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for _, child := range children[pid] {
				if _, seen := selected[child]; seen {
					continue
				}
				p, ok := snapshot[child]
				if !ok {
					continue
				}
				selected[child] = p
				pending = append(pending, child)
			}
		}
		for pid, p := range snapshot {
			if _, seen := selected[pid]; !seen && anchorsProcess(p, root.session, root.group) {
				selected[pid] = p
			}
		}
		return selected, root, true
	}
	// The session leader may already be gone while its session/process-group
	// children remain alive. Their session or group ID still equals childPID.
	if childPID > 1 {
		for pid, p := range snapshot {
			if anchorsProcess(p, childPID, childPID) {
				selected[pid] = p
			}
		}
	}
	if len(selected) == 0 {
		return nil, process{}, false
	}
	return selected, process{}, false
}

func foregroundProcess(selected map[int]process, root process, hasRoot bool) (int, string) {
	if hasRoot {
		for _, p := range selected {
			if root.foreground > 0 && p.pid == root.foreground && p.group == root.foreground {
				return p.pid, p.command
			}
		}
		return root.pid, root.command
	}
	fgPID := 0
	for pid, p := range selected {
		if p.foreground > 0 && p.pid == p.foreground && p.group == p.foreground {
			if fgPID == 0 || pid < fgPID {
				fgPID = pid
			}
		}
	}
	if fgPID == 0 {
		for pid := range selected {
			if fgPID == 0 || pid < fgPID {
				fgPID = pid
			}
		}
	}
	return fgPID, selected[fgPID].command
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
		selected, root, hasRoot := taskProcesses(snapshot, children, r.Runtime.ChildPID, r.Runtime.BrokerPID)
		if len(selected) == 0 {
			continue
		}
		cpuAvailable := false
		if hasRoot {
			oldRoot, knownRoot := previous[root.pid]
			cpuAvailable = valid && knownRoot && oldRoot.identity == root.identity
		} else {
			cpuAvailable = valid
		}
		sample := task.Resources{SampledAt: now, CPUAvailable: cpuAvailable}
		fgPID, fgCommand := foregroundProcess(selected, root, hasRoot)
		sample.ForegroundCommand = fgCommand
		cand := agentCandidate{taskID: r.Spec.ID, record: r, isHermes: specMentionsHermes(r)}
		for _, p := range selected {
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
			if !cpuAvailable {
				continue
			}
			if old, ok := previous[p.pid]; ok && old.identity == p.identity {
				if p.cpu >= old.cpu {
					sample.CPUPercent += (p.cpu - old.cpu) / elapsed * 100
				}
			} else if p.cpu > 0 {
				// Newly appeared PIDs had no baseline and used to be dropped.
				// Their accumulated time is bounded by the sample interval.
				sample.CPUPercent += p.cpu / elapsed * 100
			}
		}
		if !cpuAvailable || math.IsNaN(sample.CPUPercent) || math.IsInf(sample.CPUPercent, 0) {
			sample.CPUAvailable = false
			sample.CPUPercent = 0
		}
		sample.ForegroundPID = fgPID
		result[r.Spec.ID] = sample
		fgPIDs[r.Spec.ID] = [2]int{fgPID, root.pid}
		pidList = append(pidList, fgPID)
		if hasRoot && fgPID != root.pid {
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
