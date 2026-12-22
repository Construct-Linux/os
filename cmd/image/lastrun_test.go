package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AGENTS.md compares boot.txt, shell-startup.txt and idle.txt with the last build's: a run keeps
// the last one's directory beside its own, the one before that gone, and says how each measure
// moved.
func TestTheLastRunIsKeptAndComparedWith(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "test")
	write := func(files map[string]string) {
		t.Helper()
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(map[string]string{"report.txt": "the run before the last\n"})
	if _, err := keepLast(dir); err != nil {
		t.Fatal(err)
	}
	write(map[string]string{
		"boot.txt": "Startup finished in 3.120s (firmware) + 1.209s (loader) + 1.517s (kernel) + 2.398s (initrd) + 1min 9.818s (userspace) = 1min 18.062s \n" +
			"graphical.target reached after 9.799s in userspace.\n\nThe time when unit became active...\n",
		"shell-startup.txt": shellStart{unit: 10, complete: 12.5, extensions: []extensionLoad{{uuid: "a", state: "ACTIVE", start: 12, end: 13.25}}}.text(),
		"idle.txt":          "  0.85%    12.3/s  gnome-shell[1234]\n\n  0.85%    12.3/s  gnome-shell[1234]\n  0.10%     2.0/s  systemd[1]\n",
		"report.txt":        "the last run\n",
	})
	prev, err := keepLast(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(prev, "report.txt")); err != nil || string(b) != "the last run\n" {
		t.Fatalf("the last run's directory holds %q (%v)", b, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the new run's directory is not empty: %v %v", entries, err)
	}
	write(map[string]string{
		"boot.txt":          "Startup finished in 1.500s (kernel) + 20.250s (userspace) = 21.750s\ngraphical.target reached after 20.100s in userspace.\n",
		"shell-startup.txt": shellStart{unit: 10, complete: 13}.text(),
		"idle.txt":          "  1.25%    40.0/s  gnome-shell[999]\n",
	})
	got := compareRuns(prev, dir)
	for _, want := range []string{
		"the boot: 21.75 s, the last run's 78.06 s (-56.31)",
		"graphical.target: 20.10 s, the last run's 9.80 s (+10.30)",
		"the shell's startup: 3.00 s, the last run's 2.50 s (+0.50)",
		"the shell to its last extension: 3.00 s, the last run's 3.25 s (-0.25)",
		"the shell's CPU at rest: 1.25 %, the last run's 0.85 % (+0.40)",
		"the shell's runs at rest: 40.00 /s, the last run's 12.30 /s (+27.70)",
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("no line %q in:\n%s", want, got)
		}
	}
	// A measure only one run has is not compared; with none in both, nothing is said.
	if err := os.Remove(filepath.Join(prev, "idle.txt")); err != nil {
		t.Fatal(err)
	}
	if got := compareRuns(prev, dir); strings.Contains(got, "at rest") || !strings.Contains(got, "the boot: ") {
		t.Errorf("idle compared without the last run's idle.txt:\n%s", got)
	}
	if got := compareRuns(filepath.Join(t.TempDir(), "none"), dir); got != "" {
		t.Errorf("a first run compared with nothing: %q", got)
	}
	// The boot's total is systemd-analyze's line, not another that says " = ".
	write(map[string]string{"boot.txt": "Bootup is not yet finished = 1.000s\n"})
	if got := compareRuns(prev, dir); strings.Contains(got, "the boot: ") {
		t.Errorf("a boot that never finished compared:\n%s", got)
	}
}
