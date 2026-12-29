package metrics

import (
	"bufio"
	"context"
	"github.com/raywcm/taskdock/internal/task"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestLiveProcessSamplesMemoryAndCPU(t *testing.T) {
	ready, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	defer output.Close()
	cmd := exec.Command("/bin/sh", "-c", "(printf 'ready\\n'; while :; do :; done) & wait")
	cmd.Stdout = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
	_ = output.Close()
	if err := ready.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("busy child did not start: %q, %v", line, err)
	}
	id, _ := task.NewID()
	records := []task.Record{{Spec: task.Spec{ID: id}, Health: "online", Runtime: &task.Runtime{ChildPID: cmd.Process.Pid, BrokerPID: os.Getpid()}}}
	sampler := New()
	first := sampler.Sample(context.Background(), records)
	if first[id].MemoryBytes == 0 || first[id].CPUAvailable {
		t.Fatalf("missing memory or fabricated first CPU sample: %+v", first[id])
	}
	if first[id].ProcessCount < 2 {
		t.Fatalf("did not include shell's child process: %+v", first[id])
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(200 * time.Millisecond)
		second := sampler.Sample(context.Background(), records)
		if second[id].CPUAvailable && second[id].CPUPercent > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("busy process CPU not sampled: %+v", second[id])
		}
	}
	records[0].Runtime.BrokerPID = -1
	if len(sampler.Sample(context.Background(), records)) != 0 {
		t.Fatal("reported reused/unrelated process")
	}
}

func TestSampleIncludesReparentedSessionChildren(t *testing.T) {
	ready, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh -c "sleep 30 >/dev/null 2>&1 &"; sleep 30 >/dev/null 2>&1 & printf 'ready\n'; wait`)
	cmd.Stdout = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = output.Close()
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
	_ = ready.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("task did not become ready: %q, %v", line, err)
	}
	id, _ := task.NewID()
	records := []task.Record{{Spec: task.Spec{ID: id}, Health: "online", Runtime: &task.Runtime{ChildPID: cmd.Process.Pid, BrokerPID: os.Getpid()}}}
	sampler := New()
	deadline := time.Now().Add(3 * time.Second)
	var sample task.Resources
	for {
		sample = sampler.Sample(context.Background(), records)[id]
		// Root shell, its direct child sleep, and the reparented background
		// sleep that still shares the task's session/process group.
		if sample.ProcessCount >= 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reparented child omitted from task process count: %+v", sample)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSampleCountsShortLivedChildCPUViaCutime(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cutime/cstime accounting is Linux-specific")
	}
	ready, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	cmd := exec.Command("/bin/sh", "-c", `printf 'ready\n'; while :; do /bin/sh -c 'i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done'; done`)
	cmd.Stdout = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = output.Close()
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
	_ = ready.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(ready).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("task did not become ready: %q, %v", line, err)
	}
	id, _ := task.NewID()
	records := []task.Record{{Spec: task.Spec{ID: id}, Health: "online", Runtime: &task.Runtime{ChildPID: cmd.Process.Pid, BrokerPID: os.Getpid()}}}
	sampler := New()
	_ = sampler.Sample(context.Background(), records)
	deadline := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(200 * time.Millisecond)
		sample := sampler.Sample(context.Background(), records)[id]
		if sample.CPUAvailable && sample.CPUPercent > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("short-lived child CPU missed: %+v", sample)
		}
	}
}
