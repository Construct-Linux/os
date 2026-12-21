package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Construct-Linux/os/internal/qemu"
)

// fakeGuest is a machine's shell as the lifecycle's steps see it: a command is answered by the
// first reply whose pattern it contains, and nothing otherwise. A restart asked of it - a reboot, a
// factory reset, a power off - takes it away for a few commands, unless stuck, as a machine that
// never restarted; a power off ends its QEMU.
type fakeGuest struct {
	fm      *fakeVM
	replies [][2]string
	stuck   bool
	down    int
}

func (fg *fakeGuest) answer(script string) (string, int) {
	if strings.Contains(script, "systemctl poweroff") {
		fg.fm.powerOff()
		return "", 0
	}
	if fg.down > 0 {
		fg.down--
		return connectionRefused, 255
	}
	if !fg.stuck && (strings.Contains(script, "systemctl reboot") || strings.Contains(script, "factory-reset.target")) {
		fg.down = 3
		return "", 0
	}
	for _, r := range fg.replies {
		if strings.Contains(script, r[0]) {
			return r[1], 0
		}
	}
	return "", 0
}

// newFakeGuest is a fakeGuest on a fakeVM of its own.
func newFakeGuest(t *testing.T, stuck bool, replies ...[2]string) *fakeGuest {
	fg := &fakeGuest{stuck: stuck, replies: replies}
	fg.fm = newFakeVM(t, fg.answer)
	return fg
}

// fakeLifeRun is a lifecycle's run in dir whose machine is a fakeVM's QEMU, dir held for it
// until the test ends.
func fakeLifeRun(t *testing.T, dir string, versions map[string]string) *lifeRun {
	d, err := qemu.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Unlock() })
	m := qemu.Machine{Memory: "1G", Vars: filepath.Join(dir, "OVMF_VARS.fd"), NVMe: filepath.Join(dir, "nvme.raw"), Dir: d}
	return &lifeRun{dir: dir, versions: versions, m: m, first: m}
}

func checkOf(r *report, name string) (result, bool) {
	for _, x := range r.results {
		if x.name == name {
			return x, true
		}
	}
	return result{}, false
}

var lifeVersions = map[string]string{"v1": "20261004.1", "v2": "20261004.2", "v3": "20261004.3"}

// A factory reset is a reboot: a machine that answered all along, on the release it ran, did not
// reset, and one that went away and came back did.
func TestFactoryResetRebootsOnlyWhenTheMachineWentDown(t *testing.T) {
	for name, stuck := range map[string]bool{"stuck": true, "rebooted": false} {
		t.Run(name, func(t *testing.T) {
			newFakeGuest(t, stuck,
				[2]string{"os-release", lifeVersions["v2"] + "\n"},
				[2]string{"ls /var/home/", "cat: /etc/construct-marker: No such file or directory\n"},
				[2]string{"loginctl", "gnome-initial-setup "})
			r := &report{dir: t.TempDir()}
			synctest.Test(t, func(t *testing.T) {
				r.factoryReset(&lifeRun{versions: lifeVersions}, &guest{cid: 3})
			})
			if x, ok := checkOf(r, "factory reset reboots"); !ok || x.ok == stuck {
				t.Errorf("%+v", x)
			}
		})
	}
}

// v3 rolls back to v2 by rebooting: a machine still on v2 because it never rebooted after v3's
// stick updated it has not rolled back.
func TestRollbackNeedsTheReboot(t *testing.T) {
	for name, stuck := range map[string]bool{"stuck": true, "rebooted": false} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "v3.raw"), []byte("v3"), 0o644); err != nil {
				t.Fatal(err)
			}
			newFakeGuest(t, stuck,
				[2]string{"os-release", lifeVersions["v2"] + "\n"},
				[2]string{"construct-update@", "Finished Update from the release on sda2.\n"},
				[2]string{"/proc/uptime", "1000.00\n"},
				[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v2"] + ".efi\nconstruct_" + lifeVersions["v3"] + "+0-3.efi\n"},
				[2]string{"marker", "kept\nkept\n"})
			r := &report{dir: dir}
			synctest.Test(t, func(t *testing.T) {
				v, g, _, err := r.rollback(fakeLifeRun(t, dir, lifeVersions))
				if err != nil || v == nil {
					t.Fatalf("rollback: %v", err)
				}
				powerOff(v, g)
			})
			if x, ok := checkOf(r, "v3 rolls back to v2"); !ok || x.ok == stuck {
				t.Errorf("%+v", x)
			}
		})
	}
}
