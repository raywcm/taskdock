package metrics

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func processes(ctx context.Context) (map[int]process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	result := map[int]process{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Getuid() {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		p, ok := parseStat(pid, string(data))
		if ok {
			result[pid] = p
		}
	}
	return result, nil
}
func parseStat(pid int, line string) (process, bool) {
	end := strings.LastIndex(line, ") ")
	start := strings.IndexByte(line, '(')
	if start < 0 || end <= start {
		return process{}, false
	}
	fields := strings.Fields(line[end+2:])
	if len(fields) < 22 {
		return process{}, false
	}
	parent, e1 := strconv.Atoi(fields[1])
	user, e2 := strconv.ParseFloat(fields[11], 64)
	system, e3 := strconv.ParseFloat(fields[12], 64)
	childUser, e5 := strconv.ParseFloat(fields[13], 64)
	childSystem, e6 := strconv.ParseFloat(fields[14], 64)
	rss, e4 := strconv.ParseInt(fields[21], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil || rss < 0 {
		return process{}, false
	}
	// Linux amd64/arm64 expose /proc CPU counters in USER_HZ=100 units.
	group, _ := strconv.Atoi(fields[2])
	session, _ := strconv.Atoi(fields[3])
	foreground, _ := strconv.Atoi(fields[5])
	// cutime/cstime preserve CPU consumed by children the parent already reaped.
	// Without them short-lived commands disappear between snapshots uncounted.
	cpu := (user + system + childUser + childSystem) / 100
	return process{pid: pid, parent: parent, group: group, session: session, foreground: foreground, command: line[start+1 : end], identity: fields[19], cpu: cpu, memory: uint64(rss) * uint64(os.Getpagesize())}, true
}

func processAt(ctx context.Context, pid int) (process, bool) {
	if ctx.Err() != nil {
		return process{}, false
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return process{}, false
	}
	return parseStat(pid, string(data))
}

func processCWDs(ctx context.Context, pids []int) map[int]string {
	out := make(map[int]string, len(pids))
	for _, pid := range pids {
		if ctx.Err() != nil {
			break
		}
		if pid <= 0 {
			continue
		}
		if dir, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd")); err == nil && filepath.IsAbs(dir) {
			out[pid] = dir
		}
	}
	return out
}

func processOpenFiles(ctx context.Context, pids []int) map[int][]string {
	out := make(map[int][]string, len(pids))
	for _, pid := range pids {
		if ctx.Err() != nil {
			break
		}
		if pid <= 0 {
			continue
		}
		fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		var paths []string
		for _, entry := range entries {
			if target, err := os.Readlink(filepath.Join(fdDir, entry.Name())); err == nil && filepath.IsAbs(target) {
				paths = append(paths, target)
			}
		}
		if len(paths) > 0 {
			out[pid] = paths
		}
	}
	return out
}
