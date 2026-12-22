// Package fsx writes files that a power cut leaves whole: the machine's records - a person's
// account, their security keys, a laptop's firmware - are read at the next boot, and a file cut
// half way through it is worse than the one it replaced. It reads the one value a kernel's file
// holds, and takes the lock that keeps two processes from changing the same thing at once.
package fsx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Lock waits until no other process holds path's lock - an flock on the file, made with its
// directory when missing, which ends with the process that holds it - and holds it until the
// function it answers is called. A ctx that ends first ends the wait.
func Lock(ctx context.Context, path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ReadValue is the value a /sys or /proc file holds, at elem joined: its contents without the
// space and newline around them, or "" when it cannot be read, as a value the kernel does not give.
func ReadValue(elem ...string) string {
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// WriteFile replaces path with b, mode mode, so that whatever happens a reader finds the old file
// or the new one: written beside it, synced, renamed over it, and its directory synced so the
// new name outlives a power cut too. Its directory is made when missing.
func WriteFile(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone once renamed; left only by a failure
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return SyncDir(dir)
}

// SyncDir makes what was created, renamed and removed in dir stay so across a power cut: a
// file's own sync keeps its bytes, not its name.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil { // mutate-exempt: a directory synced or not holds the same files until a power cut
		return err
	}
	defer func() { _ = d.Close() }() // read-only
	return d.Sync()
}
