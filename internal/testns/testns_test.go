package testns

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// As runs a test again as root in a user namespace of its own, and the caller's outcome is that
// run's: it passes when the run passes, and a run that skips skips it off a CI runner.
func TestAs(t *testing.T) {
	probe := exec.Command(os.Args[0], "-test.run=^$")
	probe.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("no user namespace here: %v\n%s", err, out)
	}
	t.Setenv("CI", "")
	var root, skip *testing.T
	t.Run("root", func(t *testing.T) {
		root = t
		if !As(t, 0, 0) {
			return
		}
		if os.Getuid() != 0 || os.Getgid() != 0 {
			t.Fatalf("uid %d, gid %d", os.Getuid(), os.Getgid())
		}
	})
	t.Run("skip", func(t *testing.T) {
		skip = t
		if !As(t, 0, 0) {
			return
		}
		t.Skip("skipped in the namespace")
	})
	// In the namespace's run only one of them runs.
	if root != nil && root.Skipped() {
		t.Error("a run that passed skipped its caller")
	}
	if skip != nil && !skip.Skipped() {
		t.Error("a run that skipped did not skip its caller")
	}
}

// refusing is a coverage directory flag that takes no value.
type refusing struct{}

func (refusing) String() string   { return "" }
func (refusing) Set(string) error { return errors.New("refused") }

// A covered run's counters go to the caller's coverage directory, one made for a caller that has
// none; a run without coverage names none, and a directory that cannot be had fails the run.
func TestCoverDir(t *testing.T) {
	var given flag.FlagSet
	named := given.String("gocoverdir", "/cover", "")
	if d, err := coverDir(false, given.Lookup("gocoverdir").Value); d != "" || err != nil {
		t.Errorf("uncovered: %q, %v", d, err)
	}
	if d, err := coverDir(true, given.Lookup("gocoverdir").Value); d != "/cover" || err != nil || *named != "/cover" {
		t.Errorf("covered into /cover: %q, %v, flag %q", d, err, *named)
	}

	t.Setenv("TMPDIR", t.TempDir())
	var none flag.FlagSet
	made := none.String("gocoverdir", "", "")
	d, err := coverDir(true, none.Lookup("gocoverdir").Value)
	if err != nil || d == "" || *made != d {
		t.Fatalf("covered with none: %q, %v, flag %q", d, err, *made)
	}
	if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
		t.Errorf("the directory made: %v", err)
	}
	if _, err := coverDir(true, refusing{}); err == nil {
		t.Error("a flag that refuses the directory made gave no error")
	}
	t.Setenv("TMPDIR", "/nonexistent/testns")
	var lost flag.FlagSet
	lost.String("gocoverdir", "", "")
	if _, err := coverDir(true, lost.Lookup("gocoverdir").Value); err == nil {
		t.Error("no temporary directory to make one in gave no error")
	}
}
