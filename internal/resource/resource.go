// Package resource reads Linux cgroup limits so new sessions can be admitted
// before exhausting pid or memory headroom.
package resource

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	MinPidsHeadroom   = 16
	MinMemoryHeadroom = 16 * 1024 * 1024
)

func candidatePaths(subsystem, file string) []string {
	var out []string
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 {
				continue
			}
			rel := strings.Trim(parts[2], "/")
			if rel == "" {
				continue
			}
			if parts[1] == subsystem {
				out = append(out, filepath.Join("/sys/fs/cgroup", subsystem, rel, file))
			}
			if parts[1] == "" {
				out = append(out, filepath.Join("/sys/fs/cgroup", rel, file))
			}
		}
	}
	return append(out,
		filepath.Join("/sys/fs/cgroup", subsystem, file),
		filepath.Join("/sys/fs/cgroup", file),
	)
}

func readCgroupValue(subsystem, file string) (string, bool) {
	for _, p := range candidatePaths(subsystem, file) {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		return strings.TrimSpace(string(data)), true
	}
	return "", false
}

func readInt(subsystem, file string) (int64, bool) {
	v, ok := readCgroupValue(subsystem, file)
	if !ok || v == "" || v == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

// CheckAdmission reports an error when the current cgroup cannot safely host
// another broker and session. It is a no-op outside limited cgroups.
func CheckAdmission() error {
	if maxPids, ok := readInt("pids", "pids.max"); ok && maxPids > 0 {
		if cur, ok := readInt("pids", "pids.current"); ok && cur+MinPidsHeadroom > maxPids {
			return fmt.Errorf("cgroup pids limit reached (current %d, max %d, need %d free for a new session)", cur, maxPids, MinPidsHeadroom)
		}
	}
	if limit, ok := readInt("memory", "memory.limit_in_bytes"); ok && limit > 0 && limit < 1<<60 {
		if usage, ok := readInt("memory", "memory.usage_in_bytes"); ok && usage+MinMemoryHeadroom > limit {
			avail := max(int64(0), limit-usage) / (1024 * 1024)
			return fmt.Errorf("cgroup memory headroom too low (available %d MiB, need %d MiB)", avail, MinMemoryHeadroom/(1024*1024))
		}
	} else if limit, ok := readInt("memory", "memory.max"); ok && limit > 0 {
		if usage, ok := readInt("memory", "memory.current"); ok && usage+MinMemoryHeadroom > limit {
			avail := max(int64(0), limit-usage) / (1024 * 1024)
			return fmt.Errorf("cgroup memory headroom too low (available %d MiB, need %d MiB)", avail, MinMemoryHeadroom/(1024*1024))
		}
	}
	return nil
}

// OOMKillCount returns the cumulative cgroup oom_kill counter, or 0 when the
// counter is unavailable.
func OOMKillCount() int64 {
	for _, file := range []string{"memory.events", "memory.oom_control"} {
		v, ok := readCgroupValue("memory", file)
		if !ok {
			continue
		}
		for _, line := range strings.Split(v, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "oom_kill" {
				if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return n
				}
			}
		}
	}
	return 0
}
