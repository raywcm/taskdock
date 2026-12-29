package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "__tick" {
		for i := 1; ; i++ {
			fmt.Printf("line-%d\n", i)
			time.Sleep(10 * time.Millisecond)
		}
	}
	if len(os.Args) == 5 && os.Args[1] == "--state-dir" && os.Args[3] == "__broker" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		err := NewRoot().ExecuteContext(ctx)
		cancel()
		if err == nil {
			os.Exit(0)
		}
		var exit *ExitError
		if errors.As(err, &exit) {
			if exit.Err != nil {
				fmt.Fprintln(os.Stderr, "TaskDock:", FormatError(exit.Err))
			}
			os.Exit(exit.Code)
		}
		fmt.Fprintln(os.Stderr, "TaskDock:", FormatError(err))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func isolateCLI(t *testing.T) string {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "tdock-cli-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0700); err != nil {
		os.RemoveAll(base)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	for _, name := range []string{"run", "tmp", "tmux", "config"} {
		if err := os.Mkdir(filepath.Join(base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	t.Setenv("TMPDIR", filepath.Join(base, "tmp"))
	t.Setenv("TMUX_TMPDIR", filepath.Join(base, "tmux"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("TDOCK_STATE_DIR", filepath.Join(base, "state"))
	t.Setenv("TDOCK_SESSION", "")
	t.Setenv("TDOCK_NAME", "")
	t.Setenv("TDOCK_NAME_FILE", "")
	t.Setenv("TMUX", "")
	return base
}

func runTestCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRoot()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	if err != nil && errOut.Len() > 0 {
		return out.String() + errOut.String(), err
	}
	return out.String(), err
}

func stopAndDeleteAll(t *testing.T, manager *service.Manager) {
	t.Helper()
	ctx := context.Background()
	records, err := manager.Store.List(ctx)
	if err != nil {
		return
	}
	for _, record := range records {
		id := string(record.Spec.ID)
		_ = manager.Stop(ctx, id)
		_ = manager.Delete(ctx, id)
	}
}

func TestBrokerReadinessPipeNotInheritedByTask(t *testing.T) {
	base := isolateCLI(t)
	state := filepath.Join(base, "state")
	out, err := runTestCLI(t, "--state-dir", state, "new", "-d", "-s", "fdcheck", "--", "/bin/sh", "-c",
		`if ( : >&3 ) 2>/dev/null; then echo FD3_OPEN; else echo FD3_CLOSED; fi; echo READY; sleep 30`)
	if err != nil {
		t.Fatalf("new failed: %v (output %q)", err, out)
	}
	manager, err := service.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stopAndDeleteAll(t, manager)
	repo, err := store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	records, err := repo.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var taskID task.ID
	for _, record := range records {
		if record.Spec.Name == "fdcheck" {
			taskID = record.Spec.ID
			if record.Runtime == nil || record.Runtime.State != task.Running {
				t.Fatalf("new returned before fdcheck was running: %+v", record.Runtime)
			}
		}
	}
	if taskID == "" {
		t.Fatal("fdcheck task was not created")
	}
	logPath, err := repo.Path(taskID, "output.log")
	if err != nil {
		t.Fatal(err)
	}
	var output string
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(logPath)
		output = string(data)
		if strings.Contains(output, "READY") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.Contains(output, "FD3_OPEN") {
		t.Fatalf("task child inherited broker readiness fd 3:\n%s", output)
	}
	if !strings.Contains(output, "FD3_CLOSED") || !strings.Contains(output, "READY") {
		t.Fatalf("task output missing fd3 probe/readiness marker:\n%s", output)
	}
}

func TestConcurrentGroupedAutoNamesStayUnique(t *testing.T) {
	base := isolateCLI(t)
	state := filepath.Join(base, "state")
	manager, err := service.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stopAndDeleteAll(t, manager)
	ctx := context.Background()
	type result struct {
		name string
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			record, _, err := manager.CreateWindowWithPolicy(ctx, "g1/", "", []string{"/bin/sleep", "30"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false, service.IfExistsCreate)
			results <- result{name: record.Spec.Name, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	names := make(map[string]bool)
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent grouped create failed: %v", result.err)
		}
		if names[result.name] {
			t.Fatalf("concurrent grouped creates produced duplicate name %q", result.name)
		}
		names[result.name] = true
	}
	if len(names) != 2 || !names["g1/session1"] || !names["g1/session2"] {
		t.Fatalf("unexpected concurrent grouped names: %v", names)
	}
}

func TestSendInputClearsAlertAndMalformedFrameReturnsError(t *testing.T) {
	base := isolateCLI(t)
	state := filepath.Join(base, "state")
	manager, err := service.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stopAndDeleteAll(t, manager)
	ctx := context.Background()
	record, err := manager.Create(ctx, "alert-clear", []string{"/bin/sh", "-c", "printf '\\a'; read line; sleep 30"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		obs := manager.Observe(ctx, record)
		if obs.Runtime != nil && obs.Runtime.AlertAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for unread alert")
		}
		time.Sleep(25 * time.Millisecond)
	}

	root := NewRoot()
	root.SetIn(strings.NewReader("ack"))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--state-dir", state, "send-input", "--enter", string(record.Spec.ID)})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatalf("send-input failed: %v", err)
	}
	obs := manager.Observe(ctx, record)
	if obs.Runtime == nil || obs.Runtime.AlertAt != nil {
		t.Fatalf("expected send-input to clear unread alert, got %+v", obs.Runtime)
	}

	// Malformed framing must return a structured invalid_request Error frame.
	sockPath, err := ipc.SocketPath(manager.Store.Root(), record.Spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte{'X', 'X', protocol.Version, byte(protocol.Hello), 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	frame, err := protocol.Read(conn)
	if err != nil {
		t.Fatalf("expected structured Error frame on malformed header, got %v", err)
	}
	if frame.Kind != protocol.Error {
		t.Fatalf("expected Error frame, got kind=%d", frame.Kind)
	}
	var remote *ipc.RemoteError
	if err := ipc.FrameError(frame); !errors.As(err, &remote) || remote.Code != "invalid_request" {
		t.Fatalf("expected invalid_request error, got %v", err)
	}
}

func TestWaitShortIdleDoesNotFalseTriggerOnContinuousOutput(t *testing.T) {
	base := isolateCLI(t)
	state := filepath.Join(base, "state")
	manager, err := service.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stopAndDeleteAll(t, manager)
	ctx := context.Background()
	record, err := manager.Create(ctx, "busy-idle", []string{os.Args[0], "__tick"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		obs := manager.Observe(ctx, record)
		if obs.Runtime != nil && obs.Runtime.LastOutputAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for initial ticker output")
		}
		time.Sleep(15 * time.Millisecond)
	}
	var out bytes.Buffer
	root := NewRoot()
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--state-dir", state, "wait", "--idle", "0.08", "--timeout", "0.45s", "--json", string(record.Spec.ID)})
	err = root.ExecuteContext(ctx)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 124 {
		t.Fatalf("expected timeout exit 124 on continuous output with --idle 0.08, got err=%v out=%s", err, out.String())
	}
}
