package main

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/testns"
)

// asRoot runs the calling test again as root in namespaces of its own (testns.As), where it can
// put what a command reads at the root's own paths - /sys, /dev, /etc - over them: what construct
// reads there is no parameter, as it is not on the machine it runs on. True in that run.
func asRoot(t *testing.T) bool {
	t.Helper()
	return testns.As(t, 0, 0)
}

// over puts an empty directory of the test's own over dir, in asRoot's mount namespace, and
// answers it: what the test writes there is what the command reads under dir. keep are the
// names under dir that stay the original's - /dev's null, which every program construct runs
// is given for what it reads.
func over(t *testing.T, dir string, keep ...string) string {
	t.Helper()
	tmp := t.TempDir()
	for _, name := range keep {
		p := filepath.Join(tmp, name)
		writeFile(t, p, nil)
		if err := unix.Mount(filepath.Join(dir, name), p, "", unix.MS_BIND, ""); err != nil {
			t.Fatalf("%s over %s: %v", filepath.Join(dir, name), p, err)
		}
	}
	if err := unix.Mount(tmp, dir, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		t.Fatalf("%s over %s: %v", tmp, dir, err)
	}
	// Before the temporary directory goes, which the mounts in it would keep.
	t.Cleanup(func() {
		_ = unix.Unmount(dir, unix.MNT_DETACH)
		for _, name := range keep {
			_ = unix.Unmount(filepath.Join(tmp, name), unix.MNT_DETACH)
		}
	})
	return tmp
}
