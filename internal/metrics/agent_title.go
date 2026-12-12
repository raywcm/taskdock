package metrics

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/raywcm/taskdock/internal/task"
)

type fileStamp struct {
	modTime int64
	size    int64
	walMod  int64
	walSize int64
}

func statFileStamp(path string, checkWAL bool) (fileStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, false
	}
	st := fileStamp{modTime: info.ModTime().UnixNano(), size: info.Size()}
	if checkWAL {
		if winfo, err := os.Stat(path + "-wal"); err == nil {
			st.walMod = winfo.ModTime().UnixNano()
			st.walSize = winfo.Size()
		}
	}
	return st, true
}

type cachedClaudeSession struct {
	stamp fileStamp
	name  string
}

type cachedCodexIndex struct {
	stamp  fileStamp
	titles map[string]string
}

type cachedAgyDB struct {
	stamp  fileStamp
	titles map[string]string
}

type hermesSessionRow struct {
	id        string
	cwd       string
	startedAt float64
	endedAt   float64
	title     string
}

type cachedHermesDB struct {
	stamp fileStamp
	rows  []hermesSessionRow
}

type agentTitleCache struct {
	mu     sync.Mutex
	claude map[string]cachedClaudeSession
	codex  map[string]cachedCodexIndex
	agy    map[string]cachedAgyDB
	hermes map[string]cachedHermesDB
}

func newAgentTitleCache() *agentTitleCache {
	return &agentTitleCache{
		claude: make(map[string]cachedClaudeSession),
		codex:  make(map[string]cachedCodexIndex),
		agy:    make(map[string]cachedAgyDB),
		hermes: make(map[string]cachedHermesDB),
	}
}

type agentCandidate struct {
	taskID    task.ID
	record    task.Record
	cwd       string
	claudePID []int
	openPIDs  []int
	isHermes  bool
}

func baseCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	fields := strings.Fields(cmd)
	return strings.ToLower(filepath.Base(fields[0]))
}

func isClaudeCommand(cmd string) bool {
	b := baseCommand(cmd)
	return b == "claude" || strings.HasPrefix(b, "claude.") || strings.HasPrefix(b, "claude-")
}

func isAgyCommand(cmd string) bool {
	b := baseCommand(cmd)
	return b == "agy" || strings.HasPrefix(b, "agy-")
}

func isCodexCommand(cmd string) bool {
	b := baseCommand(cmd)
	return b == "codex" || strings.HasPrefix(b, "codex-")
}

func isHermesCommand(cmd string) bool {
	b := baseCommand(cmd)
	return b == "hermes" || strings.Contains(b, "hermes")
}

func isPythonCommand(cmd string) bool {
	b := baseCommand(cmd)
	return b == "python" || strings.HasPrefix(b, "python3") || strings.HasPrefix(b, "python2")
}

func specMentionsHermes(r task.Record) bool {
	for _, arg := range r.Spec.Command {
		if strings.Contains(strings.ToLower(filepath.Base(arg)), "hermes") {
			return true
		}
	}
	return false
}

func sanitizeAgentTitle(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, raw)
	cleaned = strings.TrimSpace(cleaned)
	for len(cleaned) > 0 {
		runes := []rune(cleaned)
		if runes[0] >= 0x2800 && runes[0] <= 0x28FF {
			cleaned = strings.TrimSpace(string(runes[1:]))
			continue
		}
		break
	}
	runes := []rune(cleaned)
	if len(runes) > 120 {
		cleaned = string(runes[:120])
	}
	return cleaned
}

// CleanPaneTitle sanitizes a terminal window/pane title (such as tmux's
// #{pane_title}) and filters out default hostnames, shell names, and paths.
func CleanPaneTitle(raw string) string {
	cleaned := sanitizeAgentTitle(raw)
	if cleaned == "" {
		return ""
	}
	lower := strings.ToLower(cleaned)
	switch lower {
	case "sh", "bash", "zsh", "fish", "ash", "dash", "ksh", "tcsh", "csh",
		"-sh", "-bash", "-zsh", "-fish", "tmux":
		return ""
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		if strings.EqualFold(cleaned, host) {
			return ""
		}
		if short, _, ok := strings.Cut(host, "."); ok && short != "" && strings.EqualFold(cleaned, short) {
			return ""
		}
	}
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "~/") || cleaned == "~" || strings.HasPrefix(cleaned, "TaskDock · ") {
		return ""
	}
	if at := strings.IndexByte(cleaned, '@'); at > 0 {
		if colon := strings.IndexByte(cleaned[at+1:], ':'); colon > 0 {
			rest := strings.TrimSpace(cleaned[at+1+colon+1:])
			if rest == "~" || strings.HasPrefix(rest, "~/") || strings.HasPrefix(rest, "/") {
				return ""
			}
		}
	}
	return cleaned
}

// PIDTarget describes an external process tree root (such as a tmux pane PID)
// whose descendant coding agent title should be resolved.
type PIDTarget struct {
	RootPID   int
	Command   string
	Dir       string
	StartedAt time.Time
}

// ResolveAgentTitles inspects the process trees rooted at each target's RootPID
// and resolves live conversation titles for claude, agy, codex, and hermes.
func (s *Sampler) ResolveAgentTitles(ctx context.Context, targets []PIDTarget) map[int]string {
	out := make(map[int]string)
	if len(targets) == 0 {
		return out
	}
	s.mu.Lock()
	snapshot := s.previous
	snapAt := s.at
	s.mu.Unlock()
	if len(snapshot) == 0 || time.Since(snapAt) > 500*time.Millisecond {
		var err error
		snapshot, err = processes(ctx)
		if err != nil {
			return out
		}
	}
	children := map[int][]int{}
	for pid, p := range snapshot {
		children[p.parent] = append(children[p.parent], pid)
	}
	hermesInstalled := false
	if hdb := hermesDefaultDB(); hdb != "" {
		if _, ok := statFileStamp(hdb, false); ok {
			hermesInstalled = true
		}
	}
	var cands []agentCandidate
	pidByKey := make(map[task.ID]int, len(targets))
	seenRoot := make(map[int]bool, len(targets))
	for _, tgt := range targets {
		if tgt.RootPID <= 0 || seenRoot[tgt.RootPID] {
			continue
		}
		if _, ok := snapshot[tgt.RootPID]; !ok {
			continue
		}
		seenRoot[tgt.RootPID] = true
		key := task.ID(fmt.Sprintf("pid:%d", tgt.RootPID))
		started := tgt.StartedAt
		var rt *task.Runtime
		if !started.IsZero() {
			rt = &task.Runtime{StartedAt: &started}
		}
		cand := agentCandidate{
			taskID:   key,
			cwd:      tgt.Dir,
			isHermes: isHermesCommand(tgt.Command),
			record:   task.Record{Spec: task.Spec{Dir: tgt.Dir}, Runtime: rt},
		}
		seen := map[int]bool{}
		pending := []int{tgt.RootPID}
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
			pending = append(pending, children[pid]...)
		}
		if len(cand.claudePID) > 0 || len(cand.openPIDs) > 0 || cand.isHermes {
			cands = append(cands, cand)
			pidByKey[key] = tgt.RootPID
		}
	}
	if len(cands) == 0 {
		return out
	}
	titles := s.titleCache()
	for key, title := range titles.resolveAll(ctx, cands) {
		if rootPID, ok := pidByKey[key]; ok {
			out[rootPID] = title
		}
	}
	return out
}

func (c *agentTitleCache) resolveAll(ctx context.Context, candidates []agentCandidate) map[task.ID]string {
	out := make(map[task.ID]string)
	if len(candidates) == 0 {
		return out
	}
	var fdPIDs []int
	seenPID := make(map[int]bool)
	for _, cand := range candidates {
		for _, pid := range cand.openPIDs {
			if pid > 0 && !seenPID[pid] {
				seenPID[pid] = true
				fdPIDs = append(fdPIDs, pid)
			}
		}
	}
	var openFiles map[int][]string
	if len(fdPIDs) > 0 {
		openFiles = processOpenFiles(ctx, fdPIDs)
	}
	for _, cand := range candidates {
		if title := c.resolveOne(ctx, cand, openFiles); title != "" {
			out[cand.taskID] = title
		}
	}
	return out
}

func (c *agentTitleCache) resolveOne(ctx context.Context, cand agentCandidate, openFiles map[int][]string) string {
	// 1. Claude Code: ~/.claude/sessions/<pid>.json
	for _, pid := range cand.claudePID {
		if title := c.claudeTitle(pid); title != "" {
			return title
		}
	}
	// Collect open file paths for this session's candidate agent PIDs.
	var paths []string
	for _, pid := range cand.openPIDs {
		paths = append(paths, openFiles[pid]...)
	}
	// 2. Antigravity (agy): <app_data_dir>/presence/<conversation_id>.lock + conversation_summaries.db
	if title := c.agyTitle(ctx, paths); title != "" {
		return title
	}
	// 3. Codex: <codex_home>/sessions/.../<uuid>.jsonl + <codex_home>/session_index.jsonl
	if title := c.codexTitle(paths); title != "" {
		return title
	}
	// 4. Hermes: <hermes_home>/state.db
	if title := c.hermesTitle(ctx, cand, paths); title != "" {
		return title
	}
	return ""
}

func claudeConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

func hermesDefaultDB() string {
	if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
		return filepath.Join(v, "state.db")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".hermes", "state.db")
}

func (c *agentTitleCache) claudeTitle(pid int) string {
	dir := claudeConfigDir()
	if dir == "" || pid <= 0 {
		return ""
	}
	return c.claudeTitleFromFile(filepath.Join(dir, "sessions", fmt.Sprintf("%d.json", pid)))
}

func (c *agentTitleCache) claudeTitleFromFile(path string) string {
	stamp, ok := statFileStamp(path, false)
	if !ok {
		c.mu.Lock()
		delete(c.claude, path)
		c.mu.Unlock()
		return ""
	}
	c.mu.Lock()
	prev, hit := c.claude[path]
	c.mu.Unlock()
	if hit && prev.stamp == stamp {
		return prev.name
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	name := sanitizeAgentTitle(doc.Name)
	c.mu.Lock()
	c.claude[path] = cachedClaudeSession{stamp: stamp, name: name}
	c.mu.Unlock()
	return name
}

func extractAgyPresence(paths []string) (appDataDir, convID string, ok bool) {
	for _, p := range paths {
		if strings.HasSuffix(p, " (deleted)") || !strings.HasSuffix(p, ".lock") {
			continue
		}
		parent := filepath.Dir(p)
		if filepath.Base(parent) != "presence" {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(p), ".lock")
		if len(id) < 8 {
			continue
		}
		return filepath.Dir(parent), id, true
	}
	return "", "", false
}

func (c *agentTitleCache) agyTitle(ctx context.Context, paths []string) string {
	appDir, convID, ok := extractAgyPresence(paths)
	if !ok {
		return ""
	}
	dbPath := filepath.Join(appDir, "conversation_summaries.db")
	stamp, exists := statFileStamp(dbPath, true)
	if !exists {
		return ""
	}
	c.mu.Lock()
	cached, hit := c.agy[dbPath]
	c.mu.Unlock()
	if hit && cached.stamp == stamp {
		return cached.titles[convID]
	}
	rows, err := querySQLiteJSON(ctx, dbPath, "SELECT conversation_id, title FROM conversation_summaries WHERE title IS NOT NULL AND title != '' ORDER BY last_modified_time DESC LIMIT 500")
	if err != nil {
		if ctx.Err() != nil {
			return ""
		}
		// Fall back if an older/test schema omits last_modified_time.
		rows, err = querySQLiteJSON(ctx, dbPath, "SELECT conversation_id, title FROM conversation_summaries WHERE title IS NOT NULL AND title != ''")
		if err != nil {
			return ""
		}
	}
	titles := make(map[string]string, len(rows))
	for _, row := range rows {
		if len(row) < 2 {
			continue
		}
		id, _ := row[0].(string)
		title, _ := row[1].(string)
		if id != "" {
			if cleaned := sanitizeAgentTitle(title); cleaned != "" {
				titles[id] = cleaned
			}
		}
	}
	c.mu.Lock()
	c.agy[dbPath] = cachedAgyDB{stamp: stamp, titles: titles}
	c.mu.Unlock()
	return titles[convID]
}

func extractCodexRollout(paths []string) (codexHome, threadID string, ok bool) {
	bestBase := ""
	for _, p := range paths {
		if strings.HasSuffix(p, " (deleted)") || !strings.HasSuffix(p, ".jsonl") {
			continue
		}
		marker := string(filepath.Separator) + "sessions" + string(filepath.Separator)
		idx := strings.LastIndex(p, marker)
		if idx <= 0 {
			continue
		}
		base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		if !strings.HasPrefix(base, "rollout-") || len(base) < 36 {
			continue
		}
		uuid := base[len(base)-36:]
		if !looksLikeUUID(uuid) {
			continue
		}
		if base > bestBase {
			bestBase = base
			codexHome = p[:idx]
			threadID = uuid
			ok = true
		}
	}
	return codexHome, threadID, ok
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		ch := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

func (c *agentTitleCache) codexTitle(paths []string) string {
	codexHome, threadID, ok := extractCodexRollout(paths)
	if !ok {
		return ""
	}
	return c.codexTitleFromIndex(filepath.Join(codexHome, "session_index.jsonl"), threadID)
}

func (c *agentTitleCache) codexTitleFromIndex(indexPath, threadID string) string {
	stamp, ok := statFileStamp(indexPath, false)
	if !ok {
		c.mu.Lock()
		delete(c.codex, indexPath)
		c.mu.Unlock()
		return ""
	}
	c.mu.Lock()
	cached, hit := c.codex[indexPath]
	c.mu.Unlock()
	if hit && cached.stamp == stamp {
		return cached.titles[threadID]
	}
	f, err := os.Open(indexPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	titles := make(map[string]string)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var doc struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			continue
		}
		if doc.ID != "" {
			if cleaned := sanitizeAgentTitle(doc.ThreadName); cleaned != "" {
				titles[doc.ID] = cleaned
			}
		}
	}
	c.mu.Lock()
	c.codex[indexPath] = cachedCodexIndex{stamp: stamp, titles: titles}
	c.mu.Unlock()
	return titles[threadID]
}

func extractHermesDB(paths []string) string {
	for _, p := range paths {
		if strings.HasSuffix(p, " (deleted)") {
			continue
		}
		if filepath.Base(p) == "state.db" && strings.Contains(strings.ToLower(p), "hermes") {
			return p
		}
	}
	return ""
}

func (c *agentTitleCache) hermesTitle(ctx context.Context, cand agentCandidate, paths []string) string {
	dbPath := extractHermesDB(paths)
	if dbPath == "" && cand.isHermes {
		dbPath = hermesDefaultDB()
	}
	if dbPath == "" {
		return ""
	}
	stamp, ok := statFileStamp(dbPath, true)
	if !ok {
		return ""
	}
	var rows []hermesSessionRow
	c.mu.Lock()
	cached, hit := c.hermes[dbPath]
	c.mu.Unlock()
	if hit && cached.stamp == stamp {
		rows = cached.rows
	} else {
		rawRows, err := querySQLiteJSON(ctx, dbPath,
			"SELECT id, COALESCE(cwd, ''), COALESCE(started_at, 0), COALESCE(ended_at, 0), title FROM sessions WHERE source IN ('cli', 'local') AND title IS NOT NULL AND title != '' ORDER BY started_at DESC LIMIT 64")
		if err != nil {
			return ""
		}
		rows = make([]hermesSessionRow, 0, len(rawRows))
		for _, r := range rawRows {
			if len(r) < 5 {
				continue
			}
			id, _ := r[0].(string)
			cwd, _ := r[1].(string)
			startedAt := asFloat(r[2])
			endedAt := asFloat(r[3])
			title, _ := r[4].(string)
			if cleaned := sanitizeAgentTitle(title); cleaned != "" {
				cleanCWD := ""
				if strings.TrimSpace(cwd) != "" {
					cleanCWD = filepath.Clean(cwd)
				}
				rows = append(rows, hermesSessionRow{
					id:        id,
					cwd:       cleanCWD,
					startedAt: startedAt,
					endedAt:   endedAt,
					title:     cleaned,
				})
			}
		}
		c.mu.Lock()
		c.hermes[dbPath] = cachedHermesDB{stamp: stamp, rows: rows}
		c.mu.Unlock()
	}
	return matchHermesSession(rows, cand.cwd, cand.record)
}

func matchHermesSession(rows []hermesSessionRow, cwd string, r task.Record) string {
	if len(rows) == 0 {
		return ""
	}
	targetDir := cwd
	if targetDir == "" {
		targetDir = r.Spec.Dir
	}
	if targetDir != "" {
		targetDir = filepath.Clean(targetDir)
	}
	var refUnix float64
	if r.Runtime != nil && r.Runtime.StartedAt != nil {
		refUnix = float64(r.Runtime.StartedAt.Unix())
	} else if !r.Spec.CreatedAt.IsZero() {
		refUnix = float64(r.Spec.CreatedAt.Unix())
	}
	// Prefer open (ended_at == 0) sessions; among them, prefer matching cwd and closest start time
	// (or most recently started when no reference timestamp is available).
	bestTitle := ""
	bestScore := math.Inf(1)
	for _, row := range rows {
		if row.endedAt > 0 {
			continue
		}
		var score float64
		if refUnix > 0 {
			score = math.Abs(row.startedAt - refUnix)
		} else {
			score = -row.startedAt
		}
		if targetDir != "" && row.cwd != "" && row.cwd != targetDir {
			score += 1e12 // heavily prefer matching cwd
		}
		if score < bestScore {
			bestScore = score
			bestTitle = row.title
		}
	}
	return bestTitle
}

func querySQLiteJSON(ctx context.Context, dbPath, query string) ([][]any, error) {
	qctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if py, err := exec.LookPath("python3"); err == nil {
		script := "import json, sqlite3, sys, urllib.parse\n" +
			"uri = 'file:' + urllib.parse.quote(sys.argv[1], safe='/:') + '?mode=ro'\n" +
			"conn = sqlite3.connect(uri, uri=True, timeout=0.3)\n" +
			"try:\n" +
			"    rows = conn.execute(sys.argv[2]).fetchall()\n" +
			"    json.dump(rows, sys.stdout, ensure_ascii=False)\n" +
			"finally:\n" +
			"    conn.close()\n"
		cmd := exec.CommandContext(qctx, py, "-c", script, dbPath, query)
		out, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		var rows [][]any
		if jerr := json.Unmarshal(out, &rows); jerr != nil {
			return nil, jerr
		}
		return rows, nil
	} else if !errors.Is(err, exec.ErrNotFound) {
		return nil, err
	}
	if sq, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.CommandContext(qctx, sq, "-readonly", "-cmd", ".timeout 300", "-noheader", "-csv", dbPath, query)
		out, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		records, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
		if err != nil {
			return nil, err
		}
		rows := make([][]any, 0, len(records))
		for _, rec := range records {
			row := make([]any, len(rec))
			for i, p := range rec {
				row[i] = p
			}
			rows = append(rows, row)
		}
		return rows, nil
	}
	return nil, exec.ErrNotFound
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	default:
		return 0
	}
}
