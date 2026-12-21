package main

import (
	"context"
	"log/slog"
	"os"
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
