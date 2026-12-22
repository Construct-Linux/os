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

// fakeWorkloads puts on PATH the workloads bench.Run runs, each done at once with a result:
// stress-ng's load and its memory run (through systemd-run's scope), schbench's latency, fio's.
func fakeWorkloads(t *testing.T) {
	t.Helper()
	fakePrograms(t, map[string]string{
		"stress-ng":   `while [ $# -gt 0 ]; do [ "$1" = --yaml ] && printf -- '- stressor: vm\n  bogo-ops-per-second-real-time: 1000.0\n' > "$2"; shift; done`,
		"systemd-run": `while [ "$1" != -- ]; do shift; done; shift; exec "$@"`,
		"schbench":    `while [ $# -gt 0 ]; do [ "$1" = -j ] && echo '{"int":{"wakeup_latency_pct99.0":100}}' > "$2"; shift; done`,
		"fio":         `echo '{"jobs":[{"jobname":"reader","read":{"clat_ns":{"percentile":{"99.000000":500000}}}}]}'`,
	})
}

// Rounds alternate the profiles A B B A, so that neither the hour nor the machine's warmth picks a
// winner, each round's every workload run under each, and the machine's settings come back after.
func TestBenchRoundsAlternate(t *testing.T) {
	if !asRoot(t) {
		return
	}
	if err := os.MkdirAll(filepath.Join(over(t, "/var/tmp"), "construct-bench"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeWorkloads(t)
	root := t.TempDir()
	swappiness := filepath.Join(root, "proc/sys/vm/swappiness")
	writeFile(t, swappiness, []byte("150"))
	// What the run reads of the machine under root.
	writeFile(t, filepath.Join(root, "proc/meminfo"), []byte("MemTotal:       16384 kB\n"))
	writeFile(t, filepath.Join(root, "proc/vmstat"), []byte("oom_kill 0\n"))
	writeFile(t, filepath.Join(root, "proc/sys/vm/drop_caches"), nil)
	kernel := bench.Profile{Name: "kernel", Settings: []bench.Setting{{Path: "proc/sys/vm/swappiness", Value: "60"}}}
	construct := bench.Profile{Name: "construct", Settings: []bench.Setting{{Path: "proc/sys/vm/swappiness", Value: "150"}}}
	var out strings.Builder
	runs, err := compare(t.Context(), &out, root, 2, 1, kernel, construct)
	if err != nil {
		t.Fatal(err)
	}
	want := "round 1, kernel settings...\nround 1, construct settings...\nround 2, construct settings...\nround 2, kernel settings...\n"
	if out.String() != want {
		t.Errorf("the rounds ran\n%s\nwant\n%s", out.String(), want)
	}
	for _, p := range []string{"kernel", "construct"} {
		if len(runs[p]) != 2 || runs[p][0] != (bench.Result{WakeupP99: 100, ReadP99: 500, VMOps: 1000}) {
			t.Errorf("%s's runs: %+v", p, runs[p])
		}
	}
	if b, _ := os.ReadFile(swappiness); string(b) != "150" {
		t.Errorf("swappiness is %q after the bench, want 150", b)
	}
}

// construct bench is root's; it compares what this machine's kernel has of the settings, says what
// it has not, and keeps the run's numbers in /var/log/construct.
func TestBenchComparesWhatTheKernelHas(t *testing.T) {
	if !asRoot(t) {
		return
	}
	// A machine without a disk whose scheduler the profiles set, and the one setting.
	if err := os.Mkdir(filepath.Join(over(t, "/sys"), "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	proc, logs := over(t, "/proc"), over(t, "/var/log")
	over(t, "/var/tmp")
	writeFile(t, filepath.Join(proc, "sys/vm/swappiness"), []byte("150\n"))
	writeFile(t, filepath.Join(proc, "sys/vm/drop_caches"), nil)
	var out strings.Builder
	if err := benchCmd(t.Context(), []string{"--rounds", "0"}, &out); err != nil {
		t.Fatalf("construct bench: %v\n%s", err, out.String())
	}
	if got := out.String(); !strings.Contains(got, "not compared: /proc/sys/vm/page-cluster, which this machine's kernel has not got\n") ||
		strings.Contains(got, "swappiness") || !strings.Contains(got, "median of each workload") {
		t.Errorf("construct bench says\n%s", got)
	}
	if saved, _ := filepath.Glob(filepath.Join(logs, "construct/bench-*.json")); len(saved) != 1 {
		t.Errorf("kept %v", saved)
	}
	if b, _ := os.ReadFile(filepath.Join(proc, "sys/vm/swappiness")); strings.TrimSpace(string(b)) != "150" {
		t.Errorf("swappiness is %q after the bench", b)
	}
	if err := benchCmd(t.Context(), []string{"--rounds", "many"}, io.Discard); err == nil {
		t.Error("rounds that are no number")
	}
}
