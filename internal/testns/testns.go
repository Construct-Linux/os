// Package testns runs a test again in a user namespace of its own, as the user and group it names,
// mapped to the caller's: the one place an unprivileged test gives a file capabilities, as root,
// or makes a file another uid's, as that uid.
package testns

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

// As runs the calling test again as uid and gid in a user namespace and reports how that run
// went. It answers true in that run and false in the caller's, which then returns. A CI runner
// that cannot make the namespace, or a run that skips, fails the test instead of skipping it:
// check.yml lets the runner make one, and what a test needs one for would go unchecked.
func As(t *testing.T, uid, gid int) bool {
	t.Helper()
	const env = "CONSTRUCT_TEST_USERNS"
	if os.Getenv(env) != "" {
		return true
	}
	// An empty -test.gocoverdir is the flag's default: a run without coverage writes none.
	dir, err := coverDir(testing.CoverMode() != "", flag.Lookup("test.gocoverdir").Value)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.gocoverdir="+dir)
	cmd.Env = append(os.Environ(), env+"="+strconv.Itoa(uid))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		t.Fatalf("as %d in a user namespace:\n%s", uid, out)
	case err != nil || bytes.Contains(out, []byte("--- SKIP")):
		if os.Getenv("CI") != "" {
			t.Fatalf("no user namespace to run as %d in: %v\n%s", uid, err, out)
		}
		t.Skipf("no user namespace to run as %d in: %v\n%s", uid, err, out)
	}
	return false
}

// coverDir is where a covered run's counters go: where the caller's go, of which its profile is
// made once its tests end; otherwise what runs only in the namespace is covered by no test, and no
// mutant of it is ever run. go test names that directory (dir); a binary given -test.coverprofile
// alone makes one only as it ends, so it is given one now, left behind since the profile is made
// after every cleanup. A run without coverage has none.
func coverDir(covered bool, dir flag.Value) (string, error) {
	if !covered {
		return "", nil
	}
	if dir.String() == "" {
		d, err := os.MkdirTemp("", "testns-cover-")
		if err != nil {
			return "", err
		}
		if err := dir.Set(d); err != nil {
			return "", err
		}
	}
	return dir.String(), nil
}
