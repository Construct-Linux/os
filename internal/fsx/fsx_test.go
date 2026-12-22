package fsx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A lock is held by one at a time, its directory made: a second waits until the first lets go,
// without spinning a CPU while it waits, and stops waiting when its ctx ends first.
func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "construct", "a.lock")
	unlock, err := Lock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	before := cpuTime(t)
	if _, err := Lock(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second lock while the first is held: %v, want it to wait until its ctx ends", err)
	}
	if spent := cpuTime(t) - before; spent > 100*time.Millisecond {
		t.Errorf("waiting 300ms for a lock took %v of CPU", spent)
	}
	unlock()
	again, err := Lock(t.Context(), path)
	if err != nil {
		t.Fatalf("the lock once let go: %v", err)
	}
	again()
}

func cpuTime(t *testing.T) time.Duration {
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// The file is replaced whole, with its mode, its directory made; nothing is left beside it.
func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "etc", "shadow")
	if err := WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("new\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "new\n" {
		t.Fatalf("%q %v", b, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o400 {
		t.Errorf("mode %v", fi.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("left beside it: %v", entries)
	}
}

// A kernel's file holds one value and a newline: the value is read alone, from the path's
// elements joined, and one the kernel does not give reads as none.
func TestReadValue(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "product_name"), []byte(" 21VVCTO1WW \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ReadValue(dir, "product_name"); got != "21VVCTO1WW" {
		t.Errorf("ReadValue = %q", got)
	}
	if got := ReadValue(dir, "product_sku"); got != "" {
		t.Errorf("a file that is not there reads %q", got)
	}
}
