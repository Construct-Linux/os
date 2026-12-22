package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The peak is the sample with the most in use and in swap together; a line that is not four
// numbers is skipped.
func TestMemPeak(t *testing.T) {
	peak, n := memPeak("12.5 2000000 0 6000000\n30.0 3500000 100000 6000000\ngarbage\n45.1 3000000 900000 6000000\n")
	if n != 3 || peak.at != 45.1 || peak.used != 3000000 || peak.swap != 900000 {
		t.Errorf("peak %+v of %d", peak, n)
	}
}

// The report says the run's peak in GiB, and memory.txt keeps every sample; a guest with no
// samples, or none that reads as one, has no peak to say, which is a skip and not a failure.
func TestMemoryIsReported(t *testing.T) {
	for _, c := range []struct {
		name, samples string
		code          int
		skipped       bool
		detail        string
	}{
		{"sampled", "10.0 1048576 524288 4194304\n20.0 2097152 0 4194304\n", 0, false,
			"peak 2.00 GiB in use + 0.00 GiB in swap, of 4.00 GiB, at 20s (2 samples; memory.txt)"},
		{"no sample read", "garbage\n", 0, true, "no samples in " + memWatch},
		{"no samples", "", 1, true, "no samples: exit status 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			newFakeVM(t, func(script string) (string, int) {
				if script == "cat "+memWatch {
					return c.samples, c.code
				}
				return "", 0
			})
			r := &report{dir: t.TempDir()}
			r.memory(&guest{cid: 3})
			// A failed command's detail goes on with what ssh said on stderr.
			if len(r.results) != 1 || r.results[0].skipped != c.skipped || !r.results[0].ok || r.results[0].detail != c.detail && (c.code == 0 || !strings.HasPrefix(r.results[0].detail, c.detail)) {
				t.Errorf("checks %+v, want skipped %v: %q", r.results, c.skipped, c.detail)
			}
			if b, err := os.ReadFile(filepath.Join(r.dir, "memory.txt")); c.code == 0 && (err != nil || string(b) != c.samples) {
				t.Errorf("memory.txt %q (%v)", b, err)
			}
		})
	}
}
