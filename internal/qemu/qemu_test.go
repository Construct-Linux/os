package qemu

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	fmt.Fprint(os.Stderr, "swtpm: one line\nswtpm: Could not open TPM state\n\n")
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
// ends before it makes its socket is refused as it ends, with how it ended and what it said last, and so is one that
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
		_, _, err := startTPM(t.TempDir())
		if !errors.As(err, &ended) || ended.ExitCode() != 3 {
			t.Errorf("an swtpm that made %s and ended: %v", makes, err)
		}
		// What it said last, which says why.
		if makes == "nothing" && (err == nil || !strings.HasSuffix(err.Error(), ": swtpm: Could not open TPM state")) {
			t.Errorf("an swtpm that said why it ended: %v", err)
		}
		gone(t, pidFile)
	}
}

// fakeQEMU puts first on PATH a qemu-system-x86_64 that makes no QMP socket and then runs then, a
// shell command, and a docker without the harness's image, so that Start runs the host's; it
// answers the file its process id is written to, once its arguments are in that file's .args, a
// line each.
func fakeQEMU(t *testing.T, then string) string {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	for name, script := range map[string]string{
		"qemu-system-x86_64": "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + pidFile + ".args\necho $$ > " + pidFile + ".new && mv " + pidFile + ".new " + pidFile + "\n" + then + "\n",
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
	attached := make(chan error, 1)
	go func() { attached <- Attach(v.QMP, v.CID).Wait() }()
	select {
	case err := <-attached:
		if err == nil {
			t.Error("a VM found by Attach was waited for")
		}
	case <-time.After(time.Second):
		t.Fatal("Wait waits for a VM found by Attach, which no process here ends")
	}
}

// started starts m on the host's fake QEMU, in a Dir of its own, and answers QEMU's arguments and
// the VM, stopped once the test ends.
func started(t *testing.T, m Machine) ([]string, *VM) {
	t.Helper()
	pidFile := fakeQEMU(t, "exec sleep 1000")
	d, err := LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Unlock() })
	m.Dir = d
	v, err := m.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Stop() })
	pidIn(t, pidFile)
	b, err := os.ReadFile(pidFile + ".args")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"), v
}

// given says whether args hold flag followed by value.
func given(args []string, flag, value string) bool {
	for i := range len(args) - 1 {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// withPrefix is the values args give flag that start with prefix.
func withPrefix(args []string, flag, prefix string) []string {
	var vs []string
	for i := range len(args) - 1 {
		if args[i] == flag && strings.HasPrefix(args[i+1], prefix) {
			vs = append(vs, args[i+1])
		}
	}
	return vs
}

// A machine without firmware variables boots its kernel directly on its disk: no firmware, and
// nothing it was not asked for - no vsock, security key or kernel options - with 4 CPUs and the
// guest at DefaultCID.
func TestAMachineBootsItsKernelDirectly(t *testing.T) {
	args, v := started(t, Machine{Memory: "2G", Kernel: "vmlinuz", Disk: "disk.ext4"})
	if !given(args, "-kernel", "vmlinuz") || !given(args, "-drive", "file=disk.ext4,if=virtio,format=raw") || !given(args, "-smp", "4") ||
		given(args, "-machine", "q35,smm=on") || len(withPrefix(args, "-device", "vhost-vsock-pci")) != 0 ||
		len(withPrefix(args, "-device", "canokey")) != 0 || len(withPrefix(args, "-smbios", "type=11,value=io.systemd.stub.kernel-cmdline-extra=")) != 0 {
		t.Errorf("QEMU was given %q", args)
	}
	if v.CID != DefaultCID {
		t.Errorf("the guest is at %d", v.CID)
	}
}

// A machine with firmware variables boots Secure Boot's firmware with them, from its first stick,
// or from its NVMe disk when it has one, which the firmware's own boot entries choose between.
func TestAMachineWithFirmwareBootsItsFirstStick(t *testing.T) {
	sticks := []string{"a.img", "b.img"}
	args, _ := started(t, Machine{Memory: "2G", Vars: "vars.fd", Sticks: sticks})
	if !given(args, "-machine", "q35,smm=on") || !given(args, "-drive", "if=pflash,format=raw,file=vars.fd") ||
		!given(args, "-drive", "if=none,id=stick1,format=raw,file=b.img") || len(withPrefix(args, "-drive", "if=none,id=nvme0")) != 0 {
		t.Errorf("QEMU was given %q", args)
	}
	if got := withPrefix(args, "-device", "usb-storage"); len(got) != 2 || got[0] != "usb-storage,bus=xhci.0,drive=stick0,removable=on,bootindex=0" ||
		got[1] != "usb-storage,bus=xhci.0,drive=stick1,removable=on" {
		t.Errorf("the sticks are %q", got)
	}
	args, _ = started(t, Machine{Memory: "2G", Vars: "vars.fd", Sticks: sticks, NVMe: "nvme.img"})
	if !given(args, "-drive", "if=none,id=nvme0,format=raw,file=nvme.img") || !given(args, "-device", "nvme,drive=nvme0,serial=construct-test") {
		t.Errorf("QEMU was given %q", args)
	}
	if got := withPrefix(args, "-device", "usb-storage"); len(got) != 2 || strings.Contains(got[0]+got[1], "bootindex") {
		t.Errorf("beside an NVMe disk, the sticks are %q", got)
	}
}

// What a machine is given for this boot: the guest's sshd at its vsock address with the key, a
// security key, and kernel options.
func TestAMachineIsGivenWhatItAsksFor(t *testing.T) {
	args, v := started(t, Machine{Memory: "2G", Kernel: "k", Disk: "d", CID: 9, PubKey: "ssh-ed25519 AAAA harness\n",
		SecurityKey: "canokey.bin", Cmdline: []string{"quiet", "rd.systemd.debug_shell"}})
	for _, want := range [][2]string{
		{"-device", "vhost-vsock-pci,guest-cid=9"},
		{"-smbios", "type=11,value=io.systemd.credential:ssh.ephemeral-authorized_keys-all=ssh-ed25519 AAAA harness"},
		{"-device", "canokey,bus=xhci.0,file=canokey.bin"},
		{"-smbios", "type=11,value=io.systemd.stub.kernel-cmdline-extra=quiet rd.systemd.debug_shell"},
	} {
		if !given(args, want[0], want[1]) {
			t.Errorf("QEMU was not given %s %s: %q", want[0], want[1], args)
		}
	}
	if v.CID != 9 {
		t.Errorf("the guest is at %d", v.CID)
	}
	if args, _ := started(t, Machine{Memory: "2G", Kernel: "k", Disk: "d", PubKey: "ssh-ed25519 AAAA"}); !given(args, "-device", "vhost-vsock-pci,guest-cid="+strconv.Itoa(DefaultCID)) {
		t.Errorf("without a CID, QEMU was given %q", args)
	}
}

// A machine in a window, to use, has half the host's CPUs, 4 at least.
func TestAMachineInAWindowHasHalfTheCPUs(t *testing.T) {
	args, _ := started(t, Machine{Memory: "2G", Kernel: "k", Disk: "d", Window: true})
	if want := strconv.Itoa(max(4, runtime.NumCPU()/2)); !given(args, "-smp", want) || !given(args, "-display", "gtk,gl=on,show-cursor=on") {
		t.Errorf("QEMU was given %q, want -smp %s", args, want)
	}
}

// The host's QEMU is given the socket of an swtpm started for it; an swtpm that does not start is
// a machine that does not either.
func TestAMachineWithATPMOnTheHost(t *testing.T) {
	tpm := t.TempDir()
	fakeSwtpm(t, "socket")
	args, _ := started(t, Machine{Memory: "2G", Kernel: "k", Disk: "d", TPM: tpm})
	if !given(args, "-chardev", "socket,id=chrtpm,path="+filepath.Join(tpm, "swtpm.sock")) || !given(args, "-device", "tpm-crb,tpmdev=tpm0") {
		t.Errorf("QEMU was given %q", args)
	}

	pidFile := fakeQEMU(t, "exec sleep 1000")
	fakeSwtpm(t, "nothing")
	d, err := LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Unlock()
	if v, err := (Machine{Dir: d, Memory: "2G", Kernel: "k", Disk: "d", TPM: t.TempDir()}).Start(); err == nil {
		_ = v.Stop()
		t.Error("a machine whose swtpm did not start started")
	}
	if _, err := os.Stat(pidFile); err == nil {
		t.Error("QEMU ran without its swtpm")
	}
}

// fakeHarness puts first on PATH a docker that has the harness's image, records each call, a line
// of its arguments, in the file it answers, and runs a container as a process that waits, its
// process id written to calls' .pid once the call is recorded.
func fakeHarness(t *testing.T) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
[ "$1" = run ] || exit 0
echo $$ > ` + calls + `.pid.new && mv ` + calls + `.pid.new ` + calls + `.pid
exec sleep 1000
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// With the harness's image built, QEMU runs in its container, named after the machine's Dir, its
// TPM's swtpm started there; a container a harness killed outright left is removed first, and the
// container goes before its client when the machine is stopped.
func TestAMachineRunsInTheHarnessContainer(t *testing.T) {
	calls := fakeHarness(t)
	fakeSwtpm(t, "nothing")
	d, err := LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Unlock()
	tpm := t.TempDir()
	v, err := Machine{Dir: d, Memory: "2G", Kernel: "k", Disk: "d", TPM: tpm}.Start()
	if err != nil {
		t.Fatal(err)
	}
	pidIn(t, calls+".pid")
	if err := v.Stop(); err == nil {
		t.Error("a quit with no QMP socket passed")
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	name := containerName(d.Path)
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(got) != 4 || got[0] != "image inspect "+harnessImage || got[1] != "rm -f "+name || got[3] != "rm -f "+name ||
		!strings.HasPrefix(got[2], "run --rm -i --name "+name+" --network host -e SWTPM_STATE="+tpm+" ") ||
		!strings.Contains(got[2], " "+harnessImage+" -nodefaults ") || !strings.Contains(got[2], " socket,id=chrtpm,path="+filepath.Join(tpm, "swtpm.sock")+" ") {
		t.Errorf("docker was asked:\n%s", b)
	}
}

// Whether the QEMU the harness runs has CanoKey is whether it lists the device, and runs.
func TestHasCanoKey(t *testing.T) {
	for script, want := range map[string]bool{
		`echo 'name "canokey", bus usb-bus, desc "CanoKey QEMU"'`:         true,
		`echo 'name "usb-tablet", bus usb-bus'`:                           false,
		`echo 'name "canokey", bus usb-bus, desc "CanoKey QEMU"'; exit 1`: false,
	} {
		fakeQEMU(t, `[ "$*" = "-device help" ] || exit 2
`+script)
		if got := HasCanoKey(); got != want {
			t.Errorf("a QEMU that says %s: %v", script, got)
		}
	}
}

// A QEMU that takes the quit is given its time to end by itself - its disks flushed, as the guest
// left them - not killed at once.
func TestAQEMUThatQuitsEndsByItself(t *testing.T) {
	quit := filepath.Join(t.TempDir(), "quit")
	pidFile := fakeQEMU(t, `while [ ! -e `+quit+` ]; do sleep 0.05; done; sleep 0.2; exit 0`)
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
	l, err := net.Listen("unix", v.QMP)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	served := make(chan struct{})
	go func() {
		defer close(served)
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		dec, enc := json.NewDecoder(c), json.NewEncoder(c)
		_ = enc.Encode(map[string]any{"QMP": map[string]any{}})
		for {
			var m map[string]any
			if dec.Decode(&m) != nil {
				return
			}
			_ = enc.Encode(map[string]any{"return": map[string]any{}})
			if m["execute"] == "quit" {
				_ = os.WriteFile(quit, nil, 0o644)
				return
			}
		}
	}()
	if err := v.Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	<-served
	if err := v.Wait(); err != nil {
		t.Errorf("QEMU ended %v, not by itself", err)
	}
}
