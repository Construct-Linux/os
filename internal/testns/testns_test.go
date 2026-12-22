package testns

import (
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
