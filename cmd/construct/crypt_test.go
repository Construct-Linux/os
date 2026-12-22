package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Construct-Linux/os/internal/program"
	"github.com/Construct-Linux/os/internal/testns"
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

// An interrupt that ends cryptsetup open once it has made /var's mapping, before it says so, leaves
// the mapping all the same: it is closed though the open failed.
func TestAnInstallInterruptedAsVarOpensClosesIt(t *testing.T) {
	dir := fakePrograms(t, map[string]string{
		"cryptsetup":          `echo "$@" >> "$d/ran"; cat > /dev/null; [ "$1" = open ] || exit 0; touch "$d/active"; exec sleep 60`,
		"systemd-cryptenroll": `[ "$1" = --recovery-key ] && echo fake-recovery-key`,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelOnceWritten(ctx, cancel, filepath.Join(dir, "active"))
	if _, err := makeVar(ctx, slog.New(slog.DiscardHandler), "/dev/fake-var", newPerson("ada", "Ada", "correct horse"), false); err == nil {
		t.Fatal("an interrupted install made /var")
	}
	if ran, err := os.ReadFile(filepath.Join(dir, "ran")); err != nil || !strings.Contains(string(ran), "close "+installVar) {
		t.Errorf("cryptsetup ran %q %v: /var stays open", ran, err)
	}
}

// An install whose reader went away - the graphical installer's window closed, construct install
// --json's records going to a pipe nobody reads - is interrupted as by Ctrl-C, and closes /var's
// mapping all the same: the next install finds nothing holding the disk. It runs as a process of
// its own, since what a write to a broken standard output does is the process's.
func TestAnInstallWhoseReaderWentAwayClosesItsVar(t *testing.T) {
	if os.Getenv("CONSTRUCT_TEST_CHILD") == t.Name() {
		ctx, stdout, stop := interruptible()
		defer stop()
		// installCmd's --json logger, on the standard output main gives it.
		log := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{ReplaceAttr: dropTime}))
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
	child := testns.Again(t, "CONSTRUCT_TEST_CHILD="+t.Name())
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

// A broken pipe that is not standard output's - a program construct runs that ends before it
// reads all it is given - is the program's business: the command goes on, where an interrupt
// would end it. A process of its own, as signals are the process's; the wait is for a signal
// that must not come.
func TestABrokenPipeOtherThanStandardOutputDoesNotInterrupt(t *testing.T) {
	if os.Getenv("CONSTRUCT_TEST_CHILD") == t.Name() {
		ctx, _, stop := interruptible()
		defer stop()
		err := (program.With{Stdin: bytes.Repeat([]byte("x"), 4<<20)}).Run(ctx, "true")
		time.Sleep(200 * time.Millisecond)
		fmt.Printf("ran: %v, interrupted: %v\n", err, ctx.Err())
		os.Exit(0)
	}
	out, err := testns.Again(t, "CONSTRUCT_TEST_CHILD="+t.Name()).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ran: <nil>, interrupted: <nil>") {
		t.Errorf("a program that left its standard input unread: %v %s", err, out)
	}
}

// With a TPM, /var is sealed to the signed policy of the running kernel image's PCR key, which
// the initrd copied to /run, the password as the TPM's PIN; a kernel image that carries none
// makes no /var, rather than one the TPM would open for any kernel.
func TestATPMOpensVarByTheKernelImagesPCRKey(t *testing.T) {
	if !asRoot(t) {
		return
	}
	run := over(t, "/run")
	dir := fakePrograms(t, map[string]string{
		"cryptsetup":          `echo cryptsetup "$@" >> "$d/ran"; cat > /dev/null`,
		"systemd-cryptenroll": `echo systemd-cryptenroll "$@" >> "$d/ran"; [ "$1" = --recovery-key ] && echo fake-recovery-key; exit 0`,
		// /var's file system is where this test stops: what follows is prepareVar's.
		"mkfs.ext4": `echo "mkfs.ext4: stopped by the test" >&2; exit 1`,
	})
	ran := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "ran"))
		_ = os.Remove(filepath.Join(dir, "ran"))
		return string(b)
	}
	ada := newPerson("ada", "Ada", "correct horse")
	if _, err := makeVar(t.Context(), slog.New(slog.DiscardHandler), "/dev/fake-var", ada, true); err == nil || !strings.Contains(err.Error(), "carries no PCR key") {
		t.Errorf("no PCR key: %v", err)
	}
	if got := ran(); strings.Contains(got, "--tpm2") || strings.Contains(got, "open") {
		t.Errorf("without a PCR key, ran\n%s", got)
	}
	writeFile(t, filepath.Join(run, "systemd/tpm2-pcr-public-key.pem"), []byte("-----BEGIN PUBLIC KEY-----\n"))
	recovery, err := makeVar(t.Context(), slog.New(slog.DiscardHandler), "/dev/fake-var", ada, true)
	if err == nil || !strings.Contains(err.Error(), "stopped by the test") || recovery != "fake-recovery-key" {
		t.Errorf("with a PCR key: %q %v", recovery, err)
	}
	if got := ran(); !strings.Contains(got, "systemd-cryptenroll --tpm2-device=auto --tpm2-with-pin=yes --tpm2-public-key="+pcrPublicKey+" --tpm2-public-key-pcrs=11 --tpm2-pcrs= /dev/fake-var\n") ||
		!strings.Contains(got, "cryptsetup open --key-file - /dev/fake-var "+installVar) {
		t.Errorf("with a PCR key, ran\n%s", got)
	}
}
