package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Construct-Linux/os/internal/qemu"
)

// fakeFirmware puts first on PATH a cp that writes the firmware's variable store, "fresh", which
// the host may not have, and copies anything else as cp does; and an swtpm that makes its socket
// and runs until it is killed (TestFakeTPM).
func fakeFirmware(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for name, script := range map[string]string{
		"cp":    "#!/bin/sh\n[ \"$1\" = /usr/share/OVMF/OVMF_VARS_4M.fd ] && { echo fresh > \"$2\"; exit; }\nPATH=${PATH#*:} exec cp \"$@\"\n",
		"swtpm": "#!/bin/sh\nFAKE_TPM=1 exec " + exe + " -test.run='^TestFakeTPM$' -- \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestFakeTPM is swtpm when fakeFirmware runs this test binary as one.
func TestFakeTPM(t *testing.T) {
	if os.Getenv("FAKE_TPM") == "" {
		return
	}
	for _, a := range os.Args {
		if path, ok := strings.CutPrefix(a, "type=unixio,path="); ok {
			if _, err := net.Listen("unix", path); err != nil {
				os.Exit(1)
			}
			time.Sleep(time.Hour)
		}
	}
	os.Exit(1)
}

// qemuUp puts first on PATH a qemu-system-x86_64 that is fm's, and ends once the QMP socket it
// was given is there, as a QEMU's is before it runs the guest: what a test sends it then arrives.
func qemuUp(t *testing.T, fm *fakeVM) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" + filepath.Join(fm.bin, "qemu-system-x86_64") + " \"$@\"; status=$?\n" +
		"prev=; for a; do [ \"$prev\" = -qmp ] && { s=${a#unix:}; s=${s%%,*}; }; prev=$a; done\n" +
		"[ -n \"$s\" ] && while [ ! -S \"$s\" ]; do sleep 0.01; done\nexit $status\n"
	if err := os.WriteFile(filepath.Join(bin, "qemu-system-x86_64"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// qemuRuns puts first on PATH a qemu-system-x86_64 whose process runs as long as its machine, until
// it is sent quit or its guest powers off, as QEMU's does. A synctest bubble's clock stands still
// while a VM waits for it.
func qemuRuns(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nFAKE_AS=qemu exec \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "qemu-system-x86_64"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// qemus waits up to 10 s for fm to have started n QEMUs, and answers the arguments of each.
func (fm *fakeVM) qemus(t *testing.T, n int) [][]string {
	t.Helper()
	var starts [][]string
	until(10*time.Second, 10*time.Millisecond, func() bool {
		fm.mu.Lock()
		defer fm.mu.Unlock()
		starts = slices.Clone(fm.starts)
		return len(starts) >= n
	})
	return starts
}

// boot -shots takes that many screens of the test disk's machine, a second apart, into
// _output/boot, and stops it; without, it leaves the machine to a person on VNC.
func TestBootShotsTheScreen(t *testing.T) {
	for _, c := range []struct {
		shots int
		files []string
	}{{0, nil}, {2, []string{"01.png", "02.png"}}} {
		t.Run(fmt.Sprint(c.shots), func(t *testing.T) {
			t.Chdir(t.TempDir())
			fm := newFakeVM(t, func(string) (string, int) { return "", 0 })
			qemuUp(t, fm)
			synctest.Test(t, func(t *testing.T) {
				if err := boot([]string{"-shots", fmt.Sprint(c.shots)}); err != nil {
					t.Error(err)
				}
			})
			if starts := fm.qemus(t, 1); len(starts) != 1 || !slices.Contains(starts[0], "-vnc") || !slices.Contains(starts[0], filepath.Join(out, "kernel", "bzImage")) {
				t.Fatalf("started %q, want the test disk's machine once, on VNC", starts)
			}
			var files []string
			for _, cmd := range fm.executed("screendump") {
				file := cmd["arguments"].(map[string]any)["filename"].(string)
				if !strings.HasSuffix(filepath.Dir(file), filepath.Join(out, "boot")) {
					t.Errorf("a screen to %s, not into %s", file, filepath.Join(out, "boot"))
				}
				files = append(files, filepath.Base(file))
			}
			if !slices.Equal(files, c.files) {
				t.Errorf("screens %q, want %q", files, c.files)
			}
			if stopped := len(fm.executed("quit")) > 0; stopped != (c.shots > 0) {
				t.Errorf("the machine stopped: %v", stopped)
			}
		})
	}
}

// head is the first 32 bytes of file, and its size: a disk is too big to read.
func head(t *testing.T, file string) (string, int64) {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		return err.Error(), 0
	}
	defer f.Close()
	b := make([]byte, 32)
	n, _ := f.Read(b)
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimRight(string(b[:n]), "\x00"), fi.Size()
}

// play keeps what its machine wrote in _output/play - the stick, the disk, the firmware's
// variables - from one run to the next, makes what is missing, and starts over with -fresh; it
// ends as its QEMU does. With no USB disk to copy, it says how to build one.
func TestPlayKeepsItsMachine(t *testing.T) {
	t.Chdir(t.TempDir())
	fakeFirmware(t)
	fm := newFakeVM(t, func(string) (string, int) { return "", 0 })
	fm.cutPower(t)
	qemuUp(t, fm)
	dir := filepath.Join(out, "play")
	stick, nvme, vars := filepath.Join(dir, "stick.raw"), filepath.Join(dir, "nvme.raw"), filepath.Join(dir, "OVMF_VARS.fd")
	if err := play(nil); err == nil || !strings.Contains(err.Error(), "task usb") || len(fm.qemus(t, 0)) > 0 {
		t.Errorf("play with no USB disk: %v", err)
	}
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), []byte("the image"))
	for _, c := range []struct {
		args []string
		// want is what each file starts with, and its size, 0 for any.
		want map[string]string
		size map[string]int64
	}{
		{nil, map[string]string{stick: "the image", nvme: "", vars: "fresh\n"}, map[string]int64{stick: 32 << 30, nvme: 64 << 30}},
		{nil, map[string]string{stick: "written", nvme: "written", vars: "written"}, nil},
		{[]string{"-fresh"}, map[string]string{stick: "the image", nvme: "", vars: "fresh\n"}, map[string]int64{stick: 32 << 30, nvme: 64 << 30}},
	} {
		if err := play(c.args); err == nil || !strings.Contains(err.Error(), "exit status 9") {
			t.Errorf("play %q ended %v, not as its QEMU did", c.args, err)
		}
		for file, want := range c.want {
			if got, size := head(t, file); got != want || c.size[file] != 0 && size != c.size[file] {
				t.Errorf("play %q: %s holds %q, %d bytes; want %q, %d", c.args, file, got, size, want, c.size[file])
			}
		}
		// What a person's machine writes to them.
		for _, file := range []string{stick, nvme, vars} {
			writeFile(t, file, []byte("written"))
		}
	}
	starts := fm.qemus(t, 3)
	if len(starts) != 3 {
		t.Fatalf("started %d machines, want 3", len(starts))
	}
	for _, want := range []string{"if=pflash,format=raw,file=" + vars, "if=none,id=stick0,format=raw,file=" + stick, "if=none,id=nvme0,format=raw,file=" + nvme} {
		if !slices.Contains(starts[2], want) {
			t.Errorf("the machine has no %s: %q", want, starts[2])
		}
	}
}

// powerOff waits for a guest that takes a moment to power off, as a person's machine does.
func TestPowerOffWaitsForTheGuest(t *testing.T) {
	var fm *fakeVM
	fm = newFakeVM(t, func(script string) (string, int) {
		if strings.Contains(script, "systemctl poweroff") {
			time.AfterFunc(200*time.Millisecond, func() {
				fm.mu.Lock()
				defer fm.mu.Unlock()
				fm.powerOff()
			})
		}
		return "", 0
	})
	qemuRuns(t)
	d, err := qemu.LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Unlock()
	v, err := qemu.Machine{Memory: "1G", Dir: d}.Start()
	if err != nil {
		t.Fatal(err)
	}
	fm.qemus(t, 1)
	if err := powerOff(v, &guest{cid: 3}); err != nil {
		t.Error(err)
	}
}
