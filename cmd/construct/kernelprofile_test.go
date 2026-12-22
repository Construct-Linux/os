package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// construct kernel-profile records every CPU's taken branches in kernel code for the minutes it
// is given, on an Intel processor, whose event perf names without libpfm4; it refuses an AMD one
// before recording anything.
func TestKernelProfileRecordsOnIntel(t *testing.T) {
	if !asRoot(t) {
		return
	}
	proc := over(t, "/proc")
	fakes := fakePrograms(t, map[string]string{"perf": `echo "$@" > "$d/recorded"`})
	recording := filepath.Join(t.TempDir(), "kernel.perf")
	writeFile(t, filepath.Join(proc, "cpuinfo"), []byte("processor\t: 0\nvendor_id\t: GenuineIntel\n"))
	var out strings.Builder
	if err := kernelProfileCmd(t.Context(), []string{"--minutes", "2", "-o", recording}, &out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(fakes, "recorded"))
	if got := strings.TrimSpace(string(b)); got != "record -e BR_INST_RETIRED.NEAR_TAKEN:k -a -N -b -c 500009 -o "+recording+" -- sleep 120" {
		t.Errorf("perf recorded %q", got)
	}
	if !strings.Contains(out.String(), "task kernel:profile PERF="+recording) {
		t.Errorf("construct kernel-profile says\n%s", out.String())
	}
	if err := os.Remove(filepath.Join(fakes, "recorded")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(proc, "cpuinfo"), []byte("processor\t: 0\nvendor_id\t: AuthenticAMD\n"))
	if err := kernelProfileCmd(t.Context(), []string{"-o", recording}, &out); err == nil || !strings.Contains(err.Error(), "only Intel") {
		t.Errorf("an AMD processor: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fakes, "recorded")); err == nil {
		t.Error("an AMD processor was recorded")
	}
	writeFile(t, filepath.Join(proc, "cpuinfo"), []byte("vendor_id\t: GenuineIntel\n"))
	fakePrograms(t, map[string]string{"perf": `echo "BR_INST_RETIRED.NEAR_TAKEN:k: event not found" >&2; exit 1`})
	if err := kernelProfileCmd(t.Context(), []string{"-o", recording}, &out); err == nil || !strings.Contains(err.Error(), "event not found") {
		t.Errorf("a perf that refused: %v", err)
	}
	if err := kernelProfileCmd(t.Context(), []string{"--minutes", "ten"}, &out); err == nil {
		t.Error("minutes that are no number")
	}
	if err := os.Remove(filepath.Join(proc, "cpuinfo")); err != nil {
		t.Fatal(err)
	}
	if err := kernelProfileCmd(t.Context(), []string{"-o", recording}, &out); err == nil {
		t.Error("a processor that says nothing of itself")
	}
}
