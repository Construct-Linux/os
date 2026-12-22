package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// The graphical installer sees whole percents, each once, per file, as slot A's step; a file of
// unknown length shows none.
func TestPercents(t *testing.T) {
	var b strings.Builder
	p := percents(slog.New(slog.NewJSONHandler(&b, &slog.HandlerOptions{ReplaceAttr: dropTime})))
	for _, done := range []int64{0, 0, 1, 50, 50, 100} {
		p("root", done, 100)
	}
	p("verity", 5, -1)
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
	err := firewallCmd(t.Context(), nil, io.Discard)
	sub, ok := strings.CutPrefix(fmt.Sprint(err), "usage: construct firewall ")
	if !ok || !strings.Contains(usage, "construct firewall   "+sub+"\n") {
		t.Errorf("construct firewall says %q; construct's usage:\n%s", err, usage)
	}
}
