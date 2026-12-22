package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/testns"
	"github.com/Construct-Linux/os/internal/update"
)

// An install goes on only when the person types the disk's name back: anything else - another
// disk's name, yes, nothing - writes nothing.
func TestAnInstallAsksForTheDisksName(t *testing.T) {
	disk := update.BlockDisk{Name: "nvme0n1", Size: 1 << 40, Model: "Samsung SSD 990 PRO 1TB"}
	var out bytes.Buffer
	if err := confirm(bufio.NewReader(strings.NewReader("nvme0n1\n")), &out, disk); err != nil {
		t.Errorf("the disk's name was not taken: %v", err)
	}
	if !strings.Contains(out.String(), "Samsung SSD 990 PRO 1TB") || !strings.Contains(out.String(), "erased") {
		t.Errorf("the prompt is %q", out.String())
	}
	for _, typed := range []string{"sda\n", "yes\n", "\n", ""} {
		if err := confirm(bufio.NewReader(strings.NewReader(typed)), &out, disk); err == nil {
			t.Errorf("%q was taken for the disk's name", typed)
		}
	}
}

// pending reads the kernel images on the ESP the machine booted from, wherever systemd mounted it
// (bootctl, as systemd-sysupdate's PathRelativeTo=esp finds it): gpt-auto takes /boot when the
// root leaves it empty, /efi otherwise.
func TestPendingReadsTheESPSystemdBootedFrom(t *testing.T) {
	esp := filepath.Join(t.TempDir(), "efi")
	for _, name := range []string{update.ImageID + "_20261211.1.efi", update.ImageID + "_20261212.1+3-0.efi"} {
		if err := os.MkdirAll(filepath.Join(esp, "EFI/Linux"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(esp, "EFI/Linux", name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fakePrograms(t, map[string]string{"bootctl": `[ "$1" = --print-esp-path ] || exit 1; echo ` + esp})
	osRelease := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(osRelease, []byte("ID=construct\nIMAGE_VERSION=20261211.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(t.TempDir(), "reboot-required")
	var out bytes.Buffer
	if err := pendingCmd(t.Context(), []string{"--mark", mark}, &out, osRelease); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mark); out.String() != "20261212.1\n" || string(b) != "20261212.1\n" {
		t.Errorf("pending said %q and marked %q, want 20261212.1", out.String(), b)
	}
}

// With nothing newer on the ESP the mark goes, and a mark already gone is no error; a mark that
// cannot be removed is, or the session would keep asking for a restart that updates nothing.
func TestPendingRemovesTheMarkWhenNothingWaits(t *testing.T) {
	esp := t.TempDir()
	writeFile(t, filepath.Join(esp, "EFI/Linux", update.ImageID+"_20261211.1.efi"), nil)
	fakePrograms(t, map[string]string{"bootctl": "echo " + esp})
	osRelease := filepath.Join(t.TempDir(), "os-release")
	writeFile(t, osRelease, []byte("ID=construct\nIMAGE_VERSION=20261211.1\n"))
	mark := filepath.Join(t.TempDir(), "reboot-required")
	writeFile(t, mark, []byte("20261211.1\n"))
	var out bytes.Buffer
	for range 2 {
		if err := pendingCmd(t.Context(), []string{"--mark", mark}, &out, osRelease); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) || out.Len() != 0 {
			t.Errorf("nothing waits, and the mark is there (%v) or pending said %q", err, out.String())
		}
	}
	writeFile(t, filepath.Join(mark, "held"), nil)
	if err := pendingCmd(t.Context(), []string{"--mark", mark}, &out, osRelease); err == nil {
		t.Error("a mark that stays was taken for removed")
	}
}

// A boot check asks systemd whether a unit is active: a unit that is not is no error, a systemctl
// that cannot be run is.
func TestSystemctlActive(t *testing.T) {
	fakePrograms(t, map[string]string{"systemctl": `[ "$1 $2" = "is-active --quiet" ] || exit 1; [ "$3" = gdm.service ]`})
	for unit, want := range map[string]bool{"gdm.service": true, "sshd.service": false} {
		if got, err := (systemctl{}).Active(t.Context(), unit); got != want || err != nil {
			t.Errorf("%s: active %v, %v; want %v", unit, got, err, want)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if got, err := (systemctl{}).Active(t.Context(), "gdm.service"); got || err == nil {
		t.Errorf("without systemctl: active %v, %v", got, err)
	}
}

// The graphical installer sees whole percents, each once, per file, as slot A's step; a file of
// unknown length, or of none, shows none.
func TestPercents(t *testing.T) {
	var b strings.Builder
	p := percents(slog.New(slog.NewJSONHandler(&b, &slog.HandlerOptions{ReplaceAttr: dropTime})))
	for _, done := range []int64{0, 0, 1, 50, 50, 100} {
		p("root", done, 100)
	}
	p("verity", 5, -1)
	p("empty", 0, 0)
	if got, want := strings.Count(b.String(), `"msg":"progress"`), 4; got != want {
		t.Errorf("%d progress records, want %d:\n%s", got, want, b.String())
	}
	if !strings.Contains(b.String(), `{"level":"INFO","msg":"progress","step":"slot-a","file":"root","percent":100}`) {
		t.Errorf("no 100%%:\n%s", b.String())
	}
}

// construct's usage gives the firewall's subcommands as construct firewall's own usage does: the
// Construct app runs firewall log --json.
func TestUsageGivesTheFirewallsSubcommands(t *testing.T) {
	err := firewallCmd(t.Context(), nil, io.Discard, t.TempDir())
	sub, ok := strings.CutPrefix(fmt.Sprint(err), "usage: construct firewall ")
	if !ok || !strings.Contains(usage, "construct firewall   "+sub+"\n") {
		t.Errorf("construct firewall says %q; construct's usage:\n%s", err, usage)
	}
}

// construct with no command prints its usage and exits 2, an unknown command is its error and
// exits 1, and run as systemd-sleep's hook - by that name - it is the hook, which a hibernation is
// nothing to. Each a process of its own: what main does is exit.
func TestMainExits(t *testing.T) {
	if args := os.Getenv("CONSTRUCT_TEST_MAIN"); args != "" {
		if err := json.Unmarshal([]byte(args), &os.Args); err != nil {
			t.Fatal(err)
		}
		main()
		return
	}
	for _, c := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"construct"}, 2, "usage:\n  construct install"},
		{[]string{"construct", "reboot"}, 1, "construct: unknown command \"reboot\""},
		{[]string{"/usr/lib/systemd/system-sleep/construct-power", "pre", "hibernate"}, 0, ""},
	} {
		args, err := json.Marshal(c.args)
		if err != nil {
			t.Fatal(err)
		}
		cmd := testns.Again(t, "CONSTRUCT_TEST_MAIN="+string(args))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err = cmd.Run()
		code := 0
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != c.code || !strings.HasPrefix(stderr.String(), c.stderr) || (c.stderr == "" && stderr.Len() != 0) {
			t.Errorf("%v: exit %d, want %d; said %q", c.args, code, c.code, stderr.String())
		}
	}
}
