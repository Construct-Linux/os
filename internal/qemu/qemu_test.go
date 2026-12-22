package qemu

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The panel QEMU is asked for is the one the guest's virtio GPU reports; without one, QEMU's own
// default.
func TestGPU(t *testing.T) {
	if d := (Machine{Width: 2880, Height: 1800}).gpu(); d != "virtio-vga,xres=2880,yres=1800" {
		t.Errorf("2880x1800: %q", d)
	}
	if d := (Machine{}).gpu(); d != "virtio-vga" {
		t.Errorf("no panel: %q", d)
	}
}

// fakeSwtpm puts first on PATH an swtpm, this test binary, that makes what makes names where
// swtpm's control socket goes: a "socket", then waits as swtpm does for a QEMU; a plain "file", or
// "nothing", then ends as an swtpm that could not start does, with status 3. It answers the file
// its process id is written to.
func fakeSwtpm(t *testing.T, makes string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(exe, filepath.Join(dir, "swtpm")); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "pid")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_SWTPM", makes)
	t.Setenv("FAKE_SWTPM_PID", pidFile)
	return pidFile
}

// fakeSwtpmMain is the swtpm fakeSwtpm puts on PATH.
func fakeSwtpmMain(makes string) {
	_ = os.WriteFile(os.Getenv("FAKE_SWTPM_PID"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	var path string
	for _, a := range os.Args[1:] {
		if p, ok := strings.CutPrefix(a, "type=unixio,path="); ok {
			path = p
		}
	}
	switch makes {
	case "socket":
		if l, err := net.Listen("unix", path); err == nil {
			time.Sleep(time.Hour)
			_ = l.Close()
		}
	case "file":
		_ = os.WriteFile(path, nil, 0o600)
	}
	os.Exit(3)
}

// gone fails t when the process whose id is in pidFile still runs.
func gone(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(pid, 0); !errors.Is(err, unix.ESRCH) {
		t.Errorf("process %d still runs: %v", pid, err)
	}
}

// A swtpm whose QEMU never comes is stopped, not left running until the harness exits; one that
// ends before it makes its socket is refused as it ends, with how it ended, and so is one that
// leaves a file that is no socket where its socket goes.
func TestAnSwtpmNoQEMUUsesIsStopped(t *testing.T) {
	pidFile := fakeSwtpm(t, "socket")
	sock, stop, err := startTPM(t.TempDir())
	if err != nil || !strings.HasSuffix(sock, "swtpm.sock") {
		t.Fatalf("startTPM = %q, %v", sock, err)
	}
	stop()
	gone(t, pidFile)

	for _, makes := range []string{"nothing", "file"} {
		pidFile = fakeSwtpm(t, makes)
		var ended *exec.ExitError
		if _, _, err := startTPM(t.TempDir()); !errors.As(err, &ended) || ended.ExitCode() != 3 {
			t.Errorf("an swtpm that made %s and ended: %v", makes, err)
		}
		gone(t, pidFile)
	}
}

// fakeQEMU puts first on PATH a qemu-system-x86_64 that makes no QMP socket and then runs then, a
// shell command, and a docker without the harness's image, so that Start runs the host's; it
// answers the file its process id is written to.
func fakeQEMU(t *testing.T, then string) string {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	for name, script := range map[string]string{
		"qemu-system-x86_64": "#!/bin/sh\necho $$ > " + pidFile + ".new && mv " + pidFile + ".new " + pidFile + "\n" + then + "\n",
		"docker":             "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
}

// pidIn waits for the process id in pidFile, which a fake writes once it runs.
func pidIn(t *testing.T, pidFile string) int {
	t.Helper()
	for range 100 {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no process id in %s", pidFile)
	return 0
}

// A machine whose QMP socket is gone - another machine's Start took it, or QEMU stopped answering -
// is ended all the same, by Stop and by Shutdown alike: the harness's defer v.Stop() waited on it
// for good, with QEMU still running.
func TestAMachineWithoutQMPIsEnded(t *testing.T) {
	for name, end := range map[string]func(*VM){
		"Stop":     func(v *VM) { _ = v.Stop() },
		"Shutdown": func(v *VM) { v.Shutdown(100 * time.Millisecond) },
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := fakeQEMU(t, "exec sleep 1000")
			d, err := LockDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer d.Unlock()
			v, err := Machine{Dir: d, Memory: "1G", Kernel: "k", Disk: "d"}.Start()
			if err != nil {
				t.Fatal(err)
			}
			pid := pidIn(t, pidFile)
			done := make(chan struct{})
			go func() { end(v); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = unix.Kill(pid, unix.SIGKILL)
				<-done
				t.Fatalf("%s had not ended a machine whose QMP socket is gone after 5 s", name)
			}
			gone(t, pidFile)
		})
	}
}

// image run -poweroff is the check that a shutdown left the disks clean, and a power cut does not:
// Shutdown says whether QEMU ended by itself, as a guest's power-off ends it, or was stopped once
// the wait was up, or ended otherwise.
func TestShutdownSaysWhetherTheGuestPoweredOff(t *testing.T) {
	for _, c := range []struct {
		name, then string
		poweredOff bool
	}{
		{"powered off", "sleep 0.2; exit 0", true},
		{"still running", "exec sleep 1000", false},
		{"ended otherwise", "sleep 0.2; exit 1", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pidFile := fakeQEMU(t, c.then)
			d, err := LockDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer d.Unlock()
			v, err := Machine{Dir: d, Memory: "1G", Kernel: "k", Disk: "d"}.Start()
			if err != nil {
				t.Fatal(err)
			}
			pidIn(t, pidFile)
			if err := v.Shutdown(2 * time.Second); (err == nil) != c.poweredOff {
				t.Errorf("Shutdown = %v; the guest powered off: %v", err, c.poweredOff)
			}
			gone(t, pidFile)
		})
	}
}

// Wait is QEMU's end, its exit status, for each caller that waits; a VM Attach found is another
// process's to wait for.
func TestWaitIsQEMUsEnd(t *testing.T) {
	pidFile := fakeQEMU(t, "sleep 0.2; exit 3")
	d, err := LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Unlock()
	v, err := Machine{Dir: d, Memory: "1G", Kernel: "k", Disk: "d"}.Start()
	if err != nil {
		t.Fatal(err)
	}
	pidIn(t, pidFile)
	for range 2 {
		var exit *exec.ExitError
		if err := v.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Errorf("Wait = %v, want QEMU's exit status 3", err)
		}
	}
	if err := Attach(v.QMP, v.CID).Wait(); err == nil {
		t.Error("a VM found by Attach was waited for")
	}
}
