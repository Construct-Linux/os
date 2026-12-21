package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An install interrupted while /var is made closes /var's mapping all the same: one left open
// holds the partition, and the next install fails as the kernel reads the new table.
func TestAnInterruptedInstallClosesItsVar(t *testing.T) {
	dir := fakePrograms(t, map[string]string{
		"cryptsetup":          `echo "$@" >> "$d/ran"; exec cat > /dev/null`,
		"systemd-cryptenroll": `[ "$1" = --recovery-key ] && echo fake-recovery-key`,
		"mkfs.ext4":           "",
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The interrupt lands as the person is laid on the new /var, which is open by then.
	log := slog.New(slog.NewTextHandler(cancelAt{"preparing /var", cancel}, nil))
	if _, err := makeVar(ctx, log, "/dev/fake-var", newPerson("ada", "Ada", "correct horse"), false); err == nil {
		t.Fatal("an interrupted install made /var")
	}
	ran, err := os.ReadFile(filepath.Join(dir, "ran"))
	if err != nil || !strings.Contains(string(ran), "open --key-file - /dev/fake-var "+installVar) {
		t.Fatalf("/var was never opened: %q %v", ran, err)
	}
	if !strings.Contains(string(ran), "close "+installVar) {
		t.Errorf("cryptsetup ran %q: /var stays open", ran)
	}
}

// An install whose reader went away - the graphical installer's window closed, construct install
// --json's records going to a pipe nobody reads - is interrupted as by Ctrl-C, and closes /var's
// mapping all the same: the next install finds nothing holding the disk. It runs as a process of
// its own, since what a write to a broken standard output does is the process's.
func TestAnInstallWhoseReaderWentAwayClosesItsVar(t *testing.T) {
	if os.Getenv("CONSTRUCT_TEST_CHILD") == t.Name() {
		ctx, stop := interruptible()
		defer stop()
		// installCmd's --json logger.
		log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropTime}))
		_, err := makeVar(ctx, log, "/dev/fake-var", newPerson("ada", "Ada", "correct horse"), false)
		fmt.Fprintln(os.Stderr, "makeVar:", err)
		os.Exit(0)
	}
	dir := fakePrograms(t, map[string]string{
		"cryptsetup":          `echo "$@" >> "$d/ran"; exec cat > /dev/null`,
		"systemd-cryptenroll": `[ "$1" = --recovery-key ] && echo fake-recovery-key`,
		"mkfs.ext4":           "",
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Gone before the first record.
	_ = r.Close()
	var stderr bytes.Buffer
	child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), "CONSTRUCT_TEST_CHILD="+t.Name())
	child.Stdout, child.Stderr = w, &stderr
	err = child.Run()
	_ = w.Close()
	ran, rerr := os.ReadFile(filepath.Join(dir, "ran"))
	if rerr != nil || !strings.Contains(string(ran), "open --key-file - /dev/fake-var "+installVar) {
		t.Fatalf("/var was never opened: %q %v; %v %s", ran, rerr, err, stderr.String())
	}
	if !strings.Contains(string(ran), "close "+installVar) {
		t.Errorf("construct ended %v, cryptsetup ran %q: /var stays open", err, ran)
	}
}
