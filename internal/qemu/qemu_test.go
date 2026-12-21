package qemu

import (
	"errors"
	"os"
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

// fakeSwtpm puts first on PATH an swtpm that makes its control socket only when socket is set,
// then waits as swtpm does for a QEMU; it answers the file its process id is written to.
func fakeSwtpm(t *testing.T, socket bool) string {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := "#!/bin/sh\necho $$ > " + pidFile + "\n"
	if socket {
		script += `for a; do case $a in type=unixio,path=*) : > "${a#type=unixio,path=}";; esac; done` + "\n"
	}
	script += "exec sleep 1000\n"
	if err := os.WriteFile(filepath.Join(dir, "swtpm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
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

// A swtpm whose QEMU never comes is stopped, not left running until the harness exits: one that
// made no socket, and one stopped because QEMU did not start.
func TestAnSwtpmNoQEMUUsesIsStopped(t *testing.T) {
	pidFile := fakeSwtpm(t, true)
	sock, stop, err := startTPM(t.TempDir())
	if err != nil || !strings.HasSuffix(sock, "swtpm.sock") {
		t.Fatalf("startTPM = %q, %v", sock, err)
	}
	stop()
	gone(t, pidFile)

	pidFile = fakeSwtpm(t, false)
	if _, _, err := startTPM(t.TempDir()); err == nil {
		t.Fatal("an swtpm without a socket was taken")
	}
	gone(t, pidFile)
}

// fakeQEMU puts first on PATH a qemu-system-x86_64 that makes no QMP socket and runs until it is
// killed, and a docker without the harness's image, so that Start runs the host's; it answers the
// file its process id is written to.
func fakeQEMU(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	for name, script := range map[string]string{
		"qemu-system-x86_64": "#!/bin/sh\necho $$ > " + pidFile + ".new && mv " + pidFile + ".new " + pidFile + "\nexec sleep 1000\n",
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
			pidFile := fakeQEMU(t)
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
