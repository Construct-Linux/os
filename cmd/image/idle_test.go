package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The session at rest is the shell's line, and the busiest process beside it when that is another;
// idle.txt keeps what the guest measured. A guest that measured nothing fails the check.
func TestIdleNamesTheBusiest(t *testing.T) {
	const shell = "  0.85%    12.3/s  gnome-shell[1234]"
	for _, c := range []struct {
		name, out string
		code      int
		ok        bool
		detail    string
	}{
		{"the shell busiest", "\n" + shell + "\n\n" + shell + "\n  0.10%     2.0/s  systemd[1]\n", 0, true,
			"the shell over 30 s: 0.85% 12.3/s gnome-shell[1234]; idle.txt"},
		{"another busier", shell + "\n\n  25.00%    40.0/s  gnome-software[77]\n" + shell + "\n", 0, true,
			"the shell over 30 s: 0.85% 12.3/s gnome-shell[1234]; the busiest 25.00% 40.0/s gnome-software[77]; idle.txt"},
		{"no shell", "\n  5.00%     3.0/s  systemd[1]\n  1.00%     1.0/s  sshd[2]\n", 0, false,
			"the shell over 30 s: 5.00% 3.0/s systemd[1]; idle.txt"},
		{"no answer", "", 1, false, "exit status 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			newFakeVM(t, func(string) (string, int) { return c.out, c.code })
			r := &report{dir: t.TempDir()}
			r.idle(&guest{cid: 3})
			// A failed command's detail goes on with what ssh said on stderr.
			if len(r.results) != 1 || r.results[0].ok != c.ok || r.results[0].detail != c.detail && (c.code == 0 || !strings.HasPrefix(r.results[0].detail, c.detail)) {
				t.Errorf("checks %+v, want ok %v: %q", r.results, c.ok, c.detail)
			}
			b, err := os.ReadFile(filepath.Join(r.dir, "idle.txt"))
			if c.code == 0 && (err != nil || string(b) != strings.TrimLeft(c.out, "\n")) {
				t.Errorf("idle.txt %q (%v)", b, err)
			}
		})
	}
}
