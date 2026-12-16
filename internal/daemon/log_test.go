package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOutputLogContinuesAfterFailedRotationAndRetries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.log")
	if err := os.WriteFile(path, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".2", []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".3", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".3", "keep"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	log, err := newOutputLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	log.size = logLimit - 1

	if n, err := log.Write([]byte("first")); err != nil || n != len("first") {
		t.Fatalf("write during failed rotation: n=%d err=%v", n, err)
	}
	if n, err := log.Write([]byte("second")); err != nil || n != len("second") {
		t.Fatalf("later write after failed rotation: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "activefirstsecond" {
		t.Fatalf("active log = %q (%v), want continued output", got, err)
	}

	if err := os.RemoveAll(path + ".3"); err != nil {
		t.Fatal(err)
	}
	if n, err := log.Write([]byte("rotated")); err != nil || n != len("rotated") {
		t.Fatalf("write after unblocking rotation: n=%d err=%v", n, err)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != "rotated" {
		t.Fatalf("rotated active log = %q (%v)", got, err)
	}
	archived, err := os.ReadFile(path + ".1")
	if err != nil || string(archived) != "activefirstsecond" {
		t.Fatalf("rotated archive = %q (%v)", archived, err)
	}
}
