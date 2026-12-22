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
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
)

// As runs the calling test again as uid and gid in a user namespace and reports how that run
// went. It answers true in that run and false in the caller's, which then returns. A CI runner
// that cannot make the namespace, or a run that skips, fails the test instead of skipping it:
// check.yml lets the runner make one, and what a test needs one for would go unchecked. The run
// has a mount namespace of its own too: what it mounts over the root's directories, as root, is
// its alone and gone with it.
func As(t *testing.T, uid, gid int) bool {
	t.Helper()
	const env = "CONSTRUCT_TEST_USERNS"
	if os.Getenv(env) != "" {
		return true
	}
	cmd := Again(t, env+"="+strconv.Itoa(uid))
	cmd.Args = append(cmd.Args, "-test.v")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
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

// Again is the command that runs the calling test again, alone, in a process of its own, with env
// added to its environment. What that run executes counts toward the caller's coverage as the
// caller's own: go test -cover's, and the map of which test runs which line that task mutate's
// gremlins selects a mutant's tests by, which would otherwise find nothing run in such a process
// and leave its mutants not covered.
func Again(t *testing.T, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), env...)
	if dir := coverDir(t); dir != "" {
		// The flag for a run that ends as tests do, the variable for one that calls os.Exit.
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	return cmd
}

// coverMu keeps one test's coverDir from racing another's, as parallel tests would.
var coverMu sync.Mutex

// coverDir is the directory this test binary merges coverage counters from as it ends, "" when it
// counts none. go test -cover names one; a binary given only -test.coverprofile, as gremlins runs
// each test for its map, makes its own at the end, which no other process could write to, so it is
// named here first: beside the profile, which gremlins removes with its own directory.
func coverDir(t *testing.T) string {
	coverMu.Lock()
	defer coverMu.Unlock()
	dir, profile := flag.Lookup("test.gocoverdir").Value, flag.Lookup("test.coverprofile").Value
	if dir.String() == "" && filepath.IsAbs(profile.String()) {
		d, err := os.MkdirTemp(filepath.Dir(profile.String()), "gocoverdir-")
		if err != nil {
			t.Fatal(err)
		}
		_ = dir.Set(d) // a string flag takes any value
	}
	return dir.String()
}
