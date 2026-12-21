package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/bench"
)

// A lower latency and more work under CONSTRUCT's settings read as better, a higher one as worse.
func TestBenchTable(t *testing.T) {
	got := benchTable(
		[]bench.Result{{WakeupP99: 2000, ReadP99: 900, VMOps: 100, OOMKills: 2}, {WakeupP99: 2200, ReadP99: 900, VMOps: 100, OOMKills: 2}, {WakeupP99: 1800, ReadP99: 900, VMOps: 100, OOMKills: 2}},
		[]bench.Result{{WakeupP99: 1000, ReadP99: 1800, VMOps: 150}, {WakeupP99: 1100, ReadP99: 1800, VMOps: 150}, {WakeupP99: 900, ReadP99: 1800, VMOps: 150}},
	)
	for _, want := range []string{"-50% better", "+100% worse", "+50% better", "-100% better"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}

// Whatever the run did, the machine's own settings are put back under its root, and a setting
// that does not come back is the command's error: the person is left on the kernel's untuned
// profile otherwise, told nothing.
func TestBenchPutsTheMachinesSettingsBack(t *testing.T) {
	root := t.TempDir()
	swappiness := filepath.Join(root, "proc/sys/vm/swappiness")
	if err := os.MkdirAll(filepath.Dir(swappiness), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swappiness, []byte("60\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	construct := bench.Profile{Name: "construct", Settings: []bench.Setting{{Path: "proc/sys/vm/swappiness", Value: "150"}}}
	if _, err := compare(t.Context(), io.Discard, root, 0, 1, bench.Profile{Name: "kernel"}, construct); err != nil {
		t.Errorf("a restore that took: %v", err)
	}
	if b, _ := os.ReadFile(swappiness); string(b) != "150" {
		t.Errorf("swappiness is %q after the bench, want 150", b)
	}
	// A setting this kernel has not got: a VM's NMI watchdog.
	refused := bench.Profile{Name: "construct", Settings: []bench.Setting{{Path: "proc/sys/kernel/nmi_watchdog", Value: "0"}}}
	if _, err := compare(t.Context(), io.Discard, root, 0, 1, bench.Profile{Name: "kernel"}, refused); err == nil || !strings.Contains(err.Error(), "nmi_watchdog") {
		t.Errorf("a restore that failed: %v", err)
	}
}
