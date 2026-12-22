package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A pipeline whose later program cannot start fails, and only once the programs it started have
// ended: none is left writing after it returns.
func TestPipelineWaitsWhenAProgramCannotStart(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ended")
	err := pipeline(dir, filepath.Join(dir, "out"), nil,
		[]string{"sh", "-c", "sleep 0.2; touch " + marker},
		[]string{filepath.Join(dir, "no-such-program")})
	if err == nil || !strings.Contains(err.Error(), "no-such-program") {
		t.Errorf("pipeline = %v, want no-such-program's error", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("pipeline returned before the program it started ended: %v", err)
	}
}

// A command that fails says why on stderr, and its error carries it: an exit status alone does
// not. What it printed on stdout is the answer, and stderr stays out of it.
func TestOutputSaysWhy(t *testing.T) {
	got, err := output(exec.Command("sh", "-c", "echo answer; echo noise >&2"))
	if err != nil || got != "answer" {
		t.Errorf("output = %q, %v; want answer", got, err)
	}
	if _, err := output(exec.Command("sh", "-c", "echo no such remote >&2; exit 128")); err == nil || !strings.Contains(err.Error(), "no such remote") {
		t.Errorf("a failure's error = %v, want what it said", err)
	}
}

// /home, /opt, /srv, /mnt and /root link into /var, as image/rootfs's construct.conf says: bake
// lays its L lines over the empty directories the packages made, and each link's directory is one
// a tmpfiles.d line of the image makes at every boot. A directory a package put files in is
// refused, as the link would hide them.
func TestTheRootLinksIntoVar(t *testing.T) {
	if _, err := exec.LookPath("systemd-tmpfiles"); err != nil {
		t.Skip("no systemd-tmpfiles here")
	}
	conf, err := os.ReadFile("../../image/rootfs/usr/lib/tmpfiles.d/" + varTmpfiles)
	if err != nil {
		t.Fatal(err)
	}
	root := tree(t, map[string]string{"usr/lib/tmpfiles.d/" + varTmpfiles: string(conf)})
	for _, d := range []string{"home", "root", "mnt", "srv"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := varLinks(root); err != nil {
		t.Fatal(err)
	}
	made, err := tmpfilesPaths("../../image/rootfs/usr/lib/tmpfiles.d")
	if err != nil {
		t.Fatal(err)
	}
	etc, err := tmpfilesPaths("../../image/rootfs/etc/tmpfiles.d")
	if err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"home": "var/home", "opt": "var/opt", "srv": "var/srv", "mnt": "var/mnt", "root": "var/roothome",
	} {
		if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != target {
			t.Errorf("/%s links to %q (%v), want %s", link, got, err, target)
		}
		if !made["/"+target] && !etc["/"+target] {
			t.Errorf("no tmpfiles.d line of the image makes /%s, which /%s links to", target, link)
		}
	}

	full := tree(t, map[string]string{"usr/lib/tmpfiles.d/" + varTmpfiles: string(conf), "opt/vendor/tool": "x"})
	if err := varLinks(full); err == nil || !strings.Contains(err.Error(), "/opt holds what the packages put there") {
		t.Errorf("a package's /opt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(full, "opt/vendor/tool")); err != nil {
		t.Errorf("the package's file in /opt: %v", err)
	}
}

// usb refuses before it builds anything what would make a build its signing steps should not
// take: the lifecycle's broken layer, a GDM that fails, outside a test build (-test), which a
// release's key never signs; and a release (-version) that checks for updates nowhere, with
// CONSTRUCT_UPDATE_URL unset, which its machines would never update from.
func TestUSBRefusesABuildNoReleaseIs(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		why  string
	}{
		"broken, not a test build":   {[]string{"-broken"}, "with -test"},
		"a release updating nowhere": {[]string{"-version", "20261004.1"}, "CONSTRUCT_UPDATE_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("CONSTRUCT_UPDATE_URL", "")
			if err := usb(c.args); !refusedFor(err, c.why) {
				t.Errorf("not refused for %s: %v", c.why, err)
			}
			if got := filesUnder(t, "."); len(got) > 0 {
				t.Errorf("wrote %q", got)
			}
		})
	}
}
