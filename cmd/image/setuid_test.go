package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// asRoot runs the calling test again as root in a user namespace of its own, the one place a test
// can give a file capabilities, and reports how that run went. It answers true in that run and
// false in the caller's, which then returns. A CI runner that cannot make the namespace fails the
// test instead of skipping it: these checks are the setuid policy's.
func asRoot(t *testing.T) bool {
	t.Helper()
	if os.Getenv("CONSTRUCT_TEST_USERNS") != "" {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "CONSTRUCT_TEST_USERNS=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		t.Fatalf("as root in a user namespace:\n%s", out)
	case err != nil || bytes.Contains(out, []byte("--- SKIP")):
		if os.Getenv("CI") != "" {
			t.Fatalf("no user namespace that can give a file capabilities: %v\n%s", err, out)
		}
		t.Skipf("no user namespace that can give a file capabilities: %v\n%s", err, out)
	}
	return false
}

// privilegedRoot is a root whose packages made every program the lists name privileged as Wolfi's
// do: privileged's and unprivileged's setuid, capable's with a file capability.
func privilegedRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, list := range []map[string]string{privileged, unprivileged} {
		for path := range list {
			setuidFile(t, root, path)
		}
	}
	for path := range capable {
		executable(t, root, path, 0o755)
		giveCapability(t, root, path)
	}
	return root
}

func executable(t *testing.T, root, path string, m fs.FileMode) {
	t.Helper()
	p := filepath.Join(root, path)
	writeFile(t, p, nil)
	if err := os.Chmod(p, m); err != nil {
		t.Fatal(err)
	}
}

func setuidFile(t *testing.T, root, path string) {
	t.Helper()
	executable(t, root, path, 0o755|fs.ModeSetuid)
}

// giveCapability gives path cap_setuid, effective, as newuidmap's package does: a struct
// vfs_cap_data of revision 2 (linux/capability.h).
func giveCapability(t *testing.T, root, path string) {
	t.Helper()
	const revision2, effective = 0x02000000, 0x1
	caps := make([]byte, 20)
	binary.LittleEndian.PutUint32(caps[0:], revision2|effective)
	binary.LittleEndian.PutUint32(caps[4:], 1<<unix.CAP_SETUID)
	if err := unix.Lsetxattr(filepath.Join(root, path), "security.capability", caps, 0); err != nil {
		t.Skipf("cannot give a file capabilities here: %v", err)
	}
}

func mode(t *testing.T, root, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()
}

func capabilities(t *testing.T, root, path string) bool {
	t.Helper()
	caps, err := hasCapabilities(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	return caps
}

func TestLimitPrivilegeClearsWhatTheImageDoesNotNeed(t *testing.T) {
	if !asRoot(t) {
		return
	}
	root := privilegedRoot(t)
	if err := limitPrivilege(root); err != nil {
		t.Fatal(err)
	}
	for path := range unprivileged {
		if m := mode(t, root, path); m&(fs.ModeSetuid|fs.ModeSetgid) != 0 || m.Perm() != 0o755 {
			t.Errorf("%s: %v, want 0755 and no setuid or setgid", path, m)
		}
	}
	for path := range privileged {
		if m := mode(t, root, path); m&fs.ModeSetuid == 0 {
			t.Errorf("%s: %v, lost its setuid bit", path, m)
		}
	}
	for path := range capable {
		if !capabilities(t, root, path) {
			t.Errorf("%s lost its capabilities", path)
		}
	}
}

// A program the image does not need privileged loses a capability a package gives it, as it loses
// a setuid bit: it would otherwise run with more rights than its caller.
func TestLimitPrivilegeClearsAnUnneededCapability(t *testing.T) {
	if !asRoot(t) {
		return
	}
	root := privilegedRoot(t)
	giveCapability(t, root, "usr/bin/mount")
	if err := limitPrivilege(root); err != nil {
		t.Fatal(err)
	}
	if capabilities(t, root, "usr/bin/mount") {
		t.Error("usr/bin/mount, which unprivileged lists, kept its file capabilities")
	}
	if m := mode(t, root, "usr/bin/mount"); m&fs.ModeSetuid != 0 {
		t.Errorf("usr/bin/mount: %v, kept its setuid bit", m)
	}
}

// A package that makes a new program setuid, or gives one file capabilities and no setuid bit,
// fails the build until someone decides.
func TestLimitPrivilegeRefusesANewPrivilegedProgram(t *testing.T) {
	for name, give := range map[string]func(t *testing.T, root, path string){
		"setuid": setuidFile,
		"capable": func(t *testing.T, root, path string) {
			executable(t, root, path, 0o755)
			giveCapability(t, root, path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if !asRoot(t) {
				return
			}
			root := privilegedRoot(t)
			give(t, root, "usr/bin/newtool")
			err := limitPrivilege(root)
			if err == nil || !strings.Contains(err.Error(), "usr/bin/newtool") {
				t.Fatalf("err = %v, want one naming usr/bin/newtool", err)
			}
		})
	}
}

// Each right is its own list's: a setuid program a package also gives capabilities, or a capable
// one it also makes setuid, holds a right nobody decided it needs.
func TestLimitPrivilegeRefusesARightItsListDoesNotGrant(t *testing.T) {
	for _, tc := range []struct {
		path string
		add  func(t *testing.T, root, path string)
	}{
		{"usr/bin/sudo", giveCapability},
		{"usr/bin/newuidmap", func(t *testing.T, root, path string) {
			if err := os.Chmod(filepath.Join(root, path), 0o755|fs.ModeSetuid); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			if !asRoot(t) {
				return
			}
			root := privilegedRoot(t)
			tc.add(t, root, tc.path)
			err := limitPrivilege(root)
			if err == nil || !strings.Contains(err.Error(), tc.path) {
				t.Fatalf("err = %v, want one naming %s", err, tc.path)
			}
		})
	}
}

// A list that names what the root no longer makes setuid, or no longer gives capabilities, is out
// of date.
func TestLimitPrivilegeRefusesAStaleEntry(t *testing.T) {
	for path, take := range map[string]func(p string) error{
		"usr/bin/sudo":      func(p string) error { return os.Chmod(p, 0o755) },
		"usr/bin/newuidmap": func(p string) error { return unix.Lremovexattr(p, "security.capability") },
	} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if !asRoot(t) {
				return
			}
			root := privilegedRoot(t)
			if err := take(filepath.Join(root, path)); err != nil {
				t.Fatal(err)
			}
			err := limitPrivilege(root)
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("err = %v, want one naming %s", err, path)
			}
		})
	}
}
