package metrics

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestParseStatIncludesSessionAndReapedChildCPU(t *testing.T) {
	fields := []string{
		"S", "1", "485", "485", "34816", "485", "4194304",
		"0", "0", "0", "0",
		"50", "25", "150", "75",
		"20", "0", "1", "0",
		"987654", "1000", "256",
	}
	line := fmt.Sprintf("%d (%s) %s", 1234, "my ) shell", strings.Join(fields, " "))
	p, ok := parseStat(1234, line)
	if !ok {
		t.Fatal("parseStat rejected valid stat line")
	}
	if p.parent != 1 || p.group != 485 || p.session != 485 || p.foreground != 485 {
		t.Fatalf("process ids mismatch: %+v", p)
	}
	if p.identity != "987654" || p.command != "my ) shell" {
		t.Fatalf("identity/command mismatch: %+v", p)
	}
	if p.cpu != 3.0 {
		t.Fatalf("cpu = %v, want 3.0 including cutime/cstime", p.cpu)
	}
	if want := uint64(256 * os.Getpagesize()); p.memory != want {
		t.Fatalf("memory = %d, want %d", p.memory, want)
	}
}
