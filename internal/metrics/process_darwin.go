package metrics

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func processes(ctx context.Context) (map[int]process, error) {
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=,ppid=,time=,rss=,lstart=,pgid=,tpgid=,sess=,ucomm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseProcesses(data), nil
}
func parseProcesses(data []byte) map[int]process {
	result := map[int]process{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 13 {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		parent, e2 := strconv.Atoi(fields[1])
		cpu, e3 := cpuTime(fields[2])
		memory, e4 := strconv.ParseUint(fields[3], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			continue
		}
		group, _ := strconv.Atoi(fields[9])
		foreground, _ := strconv.Atoi(fields[10])
		session, _ := strconv.Atoi(fields[11])
		result[pid] = process{pid: pid, parent: parent, group: group, session: session, foreground: foreground, command: strings.Join(fields[12:], " "), identity: strings.Join(fields[4:9], " "), cpu: cpu, memory: memory * 1024}
	}
	return result
}
func cpuTime(value string) (float64, error) {
	days := 0.0
	if before, after, ok := strings.Cut(value, "-"); ok {
		var err error
		days, err = strconv.ParseFloat(before, 64)
		if err != nil {
			return 0, err
		}
		value = after
	}
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("invalid CPU time")
	}
	total := 0.0
	for _, part := range parts {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, err
		}
		total = total*60 + v
	}
	return days*86400 + total, nil
}

func processAt(ctx context.Context, pid int) (process, bool) {
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(pid), "-o", "pid=,ppid=,time=,rss=,lstart=,pgid=,tpgid=,sess=,ucomm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	data, err := cmd.Output()
	if err != nil {
		return process{}, false
	}
	p, ok := parseProcesses(data)[pid]
	return p, ok
}

func processCWDs(ctx context.Context, pids []int) map[int]string {
	out := make(map[int]string, len(pids))
	if len(pids) == 0 {
		return out
	}
	list := make([]string, 0, len(pids))
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid > 0 && !seen[pid] {
			seen[pid] = true
			list = append(list, strconv.Itoa(pid))
		}
	}
	if len(list) == 0 {
		return out
	}
	qctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(qctx, "/usr/sbin/lsof", "-a", "-d", "cwd", "-Fn", "-p", strings.Join(list, ","))
	cmd.Env = append(os.Environ(), "LC_CTYPE=UTF-8")
	data, err := cmd.Output()
	if qctx.Err() != nil {
		return out
	}
	if err != nil {
		if len(data) == 0 {
			return out
		}
		if nl := bytes.LastIndexByte(data, '\n'); nl >= 0 {
			data = data[:nl+1]
		} else {
			return out
		}
	}
	return parseLsofCWDs(data)
}

func unescapeLsofPath(s string) string {
	if !strings.Contains(s, `\x`) {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				out = append(out, byte(v))
				i += 3
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func parseLsofCWDs(data []byte) map[int]string {
	out := map[int]string{}
	curPID := 0
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			curPID, _ = strconv.Atoi(line[1:])
		case 'n':
			if curPID > 0 && strings.HasPrefix(line[1:], "/") {
				out[curPID] = unescapeLsofPath(line[1:])
			}
		}
	}
	return out
}

func processOpenFiles(ctx context.Context, pids []int) map[int][]string {
	out := make(map[int][]string, len(pids))
	if len(pids) == 0 {
		return out
	}
	list := make([]string, 0, len(pids))
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid > 0 && !seen[pid] {
			seen[pid] = true
			list = append(list, strconv.Itoa(pid))
		}
	}
	if len(list) == 0 {
		return out
	}
	qctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(qctx, "/usr/sbin/lsof", "-n", "-P", "-Fn", "-p", strings.Join(list, ","))
	cmd.Env = append(os.Environ(), "LC_CTYPE=UTF-8")
	data, err := cmd.Output()
	if qctx.Err() != nil {
		return out
	}
	if err != nil {
		if len(data) == 0 {
			return out
		}
		if nl := bytes.LastIndexByte(data, '\n'); nl >= 0 {
			data = data[:nl+1]
		} else {
			return out
		}
	}
	return parseLsofOpenFiles(data)
}

func parseLsofOpenFiles(data []byte) map[int][]string {
	out := map[int][]string{}
	curPID := 0
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			curPID, _ = strconv.Atoi(line[1:])
		case 'n':
			if curPID > 0 && strings.HasPrefix(line[1:], "/") {
				out[curPID] = append(out[curPID], unescapeLsofPath(line[1:]))
			}
		}
	}
	return out
}
