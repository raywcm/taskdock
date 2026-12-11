package metrics

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

func TestClaudeTitleFromPIDFileAndCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "4242.json")
	if err := os.WriteFile(path, []byte(`{"pid":4242,"name":"Fix broker reconnect"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newAgentTitleCache()
	if got := c.claudeTitleFromFile(path); got != "Fix broker reconnect" {
		t.Fatalf("got %q, want Fix broker reconnect", got)
	}
	// Update file with newer mtime/size and confirm cache invalidates.
	time.Sleep(15 * time.Millisecond)
	if err := os.WriteFile(path, []byte(`{"pid":4242,"name":"⠂ Add group picker dialog"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.claudeTitleFromFile(path); got != "Add group picker dialog" {
		t.Fatalf("got %q, want Braille-stripped updated title", got)
	}
}

func TestCodexRolloutAndSessionIndex(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(root, "session_index.jsonl")
	indexContent := `{"id":"01a260e4-c3c3-7443-8a8e-4a644c34efaf","thread_name":"Initial title","updated_at":"2026-12-11T00:00:00Z"}` + "\n" +
		`{"id":"01a260e4-c3c3-7443-8a8e-4a644c34efaf","thread_name":"Refactor vtscreen reflow","updated_at":"2026-12-11T01:00:00Z"}` + "\n"
	if err := os.WriteFile(indexPath, []byte(indexContent), 0o600); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(root, "sessions", "2026", "12", "11", "rollout-2026-12-11T00-58-54-01a260e4-c3c3-7443-8a8e-4a644c34efaf.jsonl")
	c := newAgentTitleCache()
	if got := c.codexTitle([]string{"/dev/null", rollout}); got != "Refactor vtscreen reflow" {
		t.Fatalf("codexTitle got %q, want Refactor vtscreen reflow", got)
	}
}

func TestAgyAndHermesSQLiteTitleResolution(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required to create temporary sqlite fixtures")
	}
	root := t.TempDir()

	// 1. Antigravity (agy) presence lock + conversation_summaries.db (including custom HOME layout).
	agyDir := filepath.Join(root, ".agy2", ".gemini", "antigravity-cli")
	if err := os.MkdirAll(filepath.Join(agyDir, "presence"), 0o700); err != nil {
		t.Fatal(err)
	}
	agyDB := filepath.Join(agyDir, "conversation_summaries.db")
	convID := "e0605120-ea0b-4a46-afd1-6f861b7f056f"
	lockPath := filepath.Join(agyDir, "presence", convID+".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setupPy := `
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '')")
conn.execute("INSERT INTO conversation_summaries VALUES (?, ?)", (sys.argv[2], "训练 MOE 8x7B 调试"))
conn.commit()
conn.close()
`
	if out, err := exec.Command(py, "-c", setupPy, agyDB, convID).CombinedOutput(); err != nil {
		t.Fatalf("setup agy db: %v: %s", err, out)
	}
	c := newAgentTitleCache()
	if got := c.agyTitle(context.Background(), []string{lockPath}); got != "训练 MOE 8x7B 调试" {
		t.Fatalf("agyTitle got %q, want 训练 MOE 8x7B 调试", got)
	}

	// 2. Hermes state.db open CLI/local session matched by cwd and start time.
	hermesDir := filepath.Join(root, ".hermes")
	if err := os.MkdirAll(hermesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hermesDB := filepath.Join(hermesDir, "state.db")
	setupHermesExact := `
import sqlite3, sys
t = float(sys.argv[2])
conn = sqlite3.connect(sys.argv[1])
conn.execute("CREATE TABLE sessions (id TEXT PRIMARY KEY, source TEXT, cwd TEXT, started_at REAL, ended_at REAL, title TEXT)")
conn.execute("INSERT INTO sessions VALUES ('s1', 'local', '/tmp/other', ?, NULL, 'Other project')", (t,))
conn.execute("INSERT INTO sessions VALUES ('s2', 'local', '/tmp/taskdock', ?, NULL, 'Optimize shadow snapshot')", (t + 2,))
conn.execute("INSERT INTO sessions VALUES ('s3', 'local', '/tmp/taskdock', ?, ?, 'Old ended chat')", (t - 300, t - 100))
conn.commit()
conn.close()
`
	if out, err := exec.Command(py, "-c", setupHermesExact, hermesDB, "1797007588").CombinedOutput(); err != nil {
		t.Fatalf("setup hermes db: %v: %s", err, out)
	}
	st := time.Unix(1797007588, 0).UTC()
	cand := agentCandidate{
		cwd:      "/tmp/taskdock",
		isHermes: true,
		record: task.Record{
			Spec:    task.Spec{Dir: "/tmp/taskdock"},
			Runtime: &task.Runtime{StartedAt: &st},
		},
	}
	if got := c.hermesTitle(context.Background(), cand, []string{hermesDB}); got != "Optimize shadow snapshot" {
		t.Fatalf("hermesTitle got %q, want Optimize shadow snapshot", got)
	}
}

func TestCleanPaneTitleFiltersHostAndShellDefaults(t *testing.T) {
	host, _ := os.Hostname()
	for _, raw := range []string{"", "zsh", "bash", "/tmp/work", "~/repo", "dev@host: ~/repo", "TaskDock · work", host} {
		if got := CleanPaneTitle(raw); got != "" {
			t.Fatalf("CleanPaneTitle(%q) = %q, want empty", raw, got)
		}
	}
	if got := CleanPaneTitle("⠂ ✳ Fix tmux title"); got != "✳ Fix tmux title" {
		t.Fatalf("CleanPaneTitle got %q", got)
	}
}
