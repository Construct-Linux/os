package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Construct-Linux/os/internal/qemu"
)

// fakeGuest is a machine's shell as the lifecycle's steps see it: a command is answered by the
// first reply whose pattern it contains, and nothing otherwise; one that contains a pattern of
// lost gets no answer, ssh's connection lost while it ran. A restart asked of it - a reboot, a
// factory reset, a power off - takes it away for a few commands, unless stuck, as a machine that
// never restarted; a power off ends its QEMU.
type fakeGuest struct {
	fm      *fakeVM
	replies [][2]string
	lost    []string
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
	for _, l := range fg.lost {
		if strings.Contains(script, l) {
			return "Timeout, server UNKNOWN not responding.", 255
		}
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
				[2]string{"loginctl list-sessions", "session c2 gnome-initial-setup user yes \n"})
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

// What the lifecycle keeps for a person to read and could not write fails a check of its own: the
// report names a file that is not there. A stick update that never ended keeps the machine's
// account of it, stick-update.txt, here where a directory holds its place.
func TestALifecycleFileItCannotWriteFails(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "v3.raw"), []byte("v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "stick-update.txt", "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}
	fg := newFakeGuest(t, false, [2]string{"os-release", lifeVersions["v2"] + "\n"})
	fg.fm.boots = true
	r := &report{dir: dir}
	synctest.Test(t, func(t *testing.T) {
		v, g, _, err := r.rollback(fakeLifeRun(t, dir, lifeVersions))
		if err != nil || v == nil {
			t.Fatalf("rollback: %v", err)
		}
		powerOff(v, g)
	})
	if x, ok := checkOf(r, "file stick-update.txt"); !ok || x.ok {
		t.Errorf("stick-update.txt, which could not be written: %+v, in the report: %v", x, ok)
	}
}

// A machine that does not power off when the person shuts it down fails the step it ends: its
// shutdown hung until its power was cut, which the person sees, and which the next boot of its disk
// would otherwise hide by replaying what it left.
func TestAMachineThatDoesNotPowerOffFailsItsStep(t *testing.T) {
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprint("cut=", cut), func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			forgedSticks(t, dir)
			sg := newStickGuest(t, pullRefusals,
				[2]string{"os-release", lifeVersions["v1"] + "\n"},
				[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v1"] + ".efi\n"})
			if cut {
				sg.fm.cutPower(t)
			}
			r := &report{dir: dir}
			synctest.Test(t, func(t *testing.T) {
				if _, err := r.refuseForged(fakeLifeRun(t, dir, lifeVersions)); err != nil {
					t.Error(err)
				}
			})
			if x, ok := checkOf(r, "v1 powers off with the forged sticks in"); !ok || x.ok == cut {
				t.Errorf("%+v, in the report: %v", x, ok)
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
			fg := newFakeGuest(t, stuck,
				[2]string{"os-release", lifeVersions["v2"] + "\n"},
				[2]string{"construct-update@", "Finished Update from the release on sda2.\n"},
				[2]string{"/proc/uptime", "1000.00\n"},
				[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v2"] + ".efi\nconstruct_" + lifeVersions["v3"] + "+0-3.efi\n"},
				[2]string{"marker", "kept\nkept\n"})
			fg.fm.boots = true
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

// pullRefusals are systemd-pull's words when it refuses each of image forge's sticks, as the
// systemd the image ships says them (v263: src/import/pull-raw.c, pull-common.c, pull-job.c).
var pullRefusals = map[string]string{
	"unsigned": "Transfer failed: Couldn't read a file:// file\nFailed to retrieve signature file, cannot verify. (Try --verify=no?)",
	"badsig":   "gpg: verify signatures failed: Unexpected error\nDOWNLOAD INVALID: Signature verification failed.",
	"sums":     "gpg: BAD signature from \"Construct test release\" [unknown]\nDOWNLOAD INVALID: Signature verification failed.",
	"uki":      "Checksum of downloaded resource does not match expected checksum, yikes.",
}

// stickGuest is a fakeGuest whose construct-update@ journal is what each stick plugged in made its
// unit say at this boot, as journalctl -o cat prints it: a release's stick updated, and a forged
// one refused with refusals' words for it - its forgery is its file's name, v2-<forgery>.
type stickGuest struct {
	*fakeGuest
	refusals map[string]string
	journal  []string
	nodes    map[string]string
}

func newStickGuest(t *testing.T, refusals map[string]string, replies ...[2]string) *stickGuest {
	sg := &stickGuest{fakeGuest: &fakeGuest{replies: replies}, refusals: refusals, nodes: map[string]string{}}
	sg.fm = newFakeVM(t, sg.answer)
	sg.fm.boots = true
	sg.fm.started = func(args []string) {
		sg.journal = nil
		for i, a := range args {
			if f, ok := strings.CutPrefix(a, "if=none,id=stick"); ok && args[i-1] == "-drive" {
				sg.plugged(f[strings.Index(f, "file=")+len("file="):])
			}
		}
	}
	sg.fm.sent = func(cmd map[string]any) {
		a, _ := cmd["arguments"].(map[string]any)
		switch cmd["execute"] {
		case "blockdev-add":
			file, _ := a["file"].(map[string]any)
			sg.nodes[a["node-name"].(string)], _ = file["filename"].(string)
		case "device_add":
			sg.plugged(sg.nodes[a["drive"].(string)])
		}
	}
	return sg
}

// plugged is what the unit a stick starts says, on the device name the kernel gives every stick
// plugged in after the last was pulled out.
func (sg *stickGuest) plugged(file string) {
	const unit = "Update from the release on sda2"
	sg.journal = append(sg.journal, "Starting "+unit+"...",
		"\u2935\ufe0f Acquiring manifest file file:///run/construct/update/SHA256SUMS\u2026")
	_, forgery, forged := strings.Cut(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), "-")
	if !forged {
		sg.journal = append(sg.journal, "Finished "+unit+".")
		return
	}
	sg.journal = append(sg.journal, strings.Split(sg.refusals[forgery], "\n")...)
	sg.journal = append(sg.journal, "(sd-pull) failed with exit status 1.",
		"construct-update@sda2.service: Main process exited, code=exited, status=1/FAILURE",
		"construct-update@sda2.service: Failed with result 'exit-code'.",
		"Failed to start "+unit+".")
}

func (sg *stickGuest) answer(script string) (string, int) {
	if strings.Contains(script, "construct-update@") && !slices.ContainsFunc(sg.lost, func(l string) bool { return strings.Contains(script, l) }) {
		return strings.Join(sg.journal, "\n") + "\n", 0
	}
	return sg.fakeGuest.answer(script)
}

// forgedSticks writes in dir the release sticks a lifecycle's refuseForged plugs in.
func forgedSticks(t *testing.T, dir string) {
	for _, f := range []string{"unsigned", "badsig", "sums", "uki"} {
		if err := os.WriteFile(filepath.Join(dir, "v2-"+f+".raw"), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A check that something is absent passes only on an answer: a guest that did not say what is in
// its ESP, or in /var/home, did not say that v2 or the person is not there.
func TestNoAnswerIsNoAbsence(t *testing.T) {
	v1 := lifeVersions["v1"]
	steps := []struct {
		name, check, lost string
		boots             bool
		run               func(r *report, l *lifeRun)
	}{
		{"factory reset", "factory reset forgets the person", "ls /var/home/", false, func(r *report, l *lifeRun) {
			r.factoryReset(l, &guest{cid: 3})
		}},
		{"forged stick", "refuse a stick: badsig", "ls /boot/EFI/Linux/", true, func(r *report, l *lifeRun) {
			if _, err := r.refuseForged(l); err != nil {
				t.Error(err)
			}
		}},
		{"stable", "stable has nothing newer", "ls /boot/EFI/Linux/", true, func(r *report, l *lifeRun) {
			r.urlUpdate(l, &updateCDN{url: "http://10.0.2.2:1"})
		}},
	}
	for _, s := range steps {
		for _, answered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s answered %v", s.name, answered), func(t *testing.T) {
				t.Chdir(t.TempDir())
				dir := t.TempDir()
				forgedSticks(t, dir)
				sg := newStickGuest(t, pullRefusals,
					[2]string{"os-release", v1 + "\n"},
					[2]string{"ls /var/home/", "cat: /etc/construct-marker: No such file or directory\n"},
					[2]string{"ls /boot/EFI/Linux/", "construct_" + v1 + ".efi\n"},
					[2]string{"loginctl list-sessions", "session c2 gnome-initial-setup user yes \n"},
					[2]string{"is-active", "active\n"})
				sg.fm.boots = s.boots
				if !answered {
					sg.lost = []string{s.lost}
				}
				r := &report{dir: dir}
				synctest.Test(t, func(t *testing.T) { s.run(r, fakeLifeRun(t, dir, lifeVersions)) })
				if x, ok := checkOf(r, s.check); !ok || x.ok != answered {
					t.Errorf("%+v", x)
				}
			})
		}
	}
}

// sudo -n asks for the password by refusing with status 1; a sudo that could not run at all, or
// was not allowed to, did not ask.
func TestSudoAsksForThePasswordByItsStatus(t *testing.T) {
	for out, asks := range map[string]bool{
		"sudo: a password is required\nrc=1\n":  true,
		"sh: sudo: not found\nrc=127\n":         false,
		"sh: sudo: Permission denied\nrc=126\n": false,
		"rc=0\n":                                false,
	} {
		newFakeGuest(t, false, [2]string{"sudo -n true", out})
		r := &report{dir: t.TempDir()}
		synctest.Test(t, func(t *testing.T) { r.person(&guest{cid: 3}) })
		if x, ok := checkOf(r, "sudo asks for the password"); !ok || x.ok != asks {
			t.Errorf("%q: %+v", out, x)
		}
	}
}

// A forged stick is refused for what it forges: one refused in another forgery's words was refused
// for something else, and says nothing of the check its forgery is there to try.
func TestForgedSticksAreRefusedForTheirForgery(t *testing.T) {
	others := map[string]string{
		"unsigned": pullRefusals["uki"],
		"badsig":   pullRefusals["unsigned"],
		"sums":     pullRefusals["uki"],
		"uki":      pullRefusals["sums"],
	}
	for name, refusals := range map[string]map[string]string{"own": pullRefusals, "another's": others} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			forgedSticks(t, dir)
			newStickGuest(t, refusals,
				[2]string{"os-release", lifeVersions["v1"] + "\n"},
				[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v1"] + ".efi\n"})
			r := &report{dir: dir}
			synctest.Test(t, func(t *testing.T) {
				if _, err := r.refuseForged(fakeLifeRun(t, dir, lifeVersions)); err != nil {
					t.Error(err)
				}
			})
			for forgery := range pullRefusals {
				if x, ok := checkOf(r, "refuse a stick: "+forgery); !ok || x.ok != (name == "own") {
					t.Errorf("%+v", x)
				}
			}
		})
	}
}

// A lifecycle that stops before its report - here at a release it was not given - leaves nothing
// of the last run's to read as its own, and keeps the releases task test:lifecycle put beside it.
func TestLifecycleClearsTheLastRun(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(out, "lifecycle")
	stale := []string{"report.json", "report.txt", "install.png", "reboot-notice.txt", "stick-update.txt", "units/gdm.service.log", "v1.stick", "nvme.raw"}
	kept := []string{"v1.raw", "v1.version", "v1.release/SHA256SUMS", "v2-uki.raw"}
	for _, f := range append(stale, kept...) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte("20261004.1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := lifecycle([]string{"-keys", ".cache/test-keys"}); err == nil {
		t.Fatal("a lifecycle without v2 ran")
	}
	for _, f := range stale {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("the last run's %s is still there", f)
		}
	}
	for _, f := range kept {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("the release's %s: %v", f, err)
		}
	}
}

// GDM logs the person in when it gets to it: a session that is not there at the first look, on a
// machine slower than the last one, is still the person's login at boot.
func TestPersonIsLoggedInWhenGDMGetsToIt(t *testing.T) {
	looks := 0
	fg := &fakeGuest{}
	fg.fm = newFakeVM(t, func(script string) (string, int) {
		if !strings.Contains(script, "loginctl list-sessions") {
			return fg.answer(script)
		}
		if looks++; looks == 1 {
			return "", 0
		}
		return "session 2 " + lifecycleUser + " user yes \nsession c1 gdm greeter no \n", 0
	})
	r := &report{dir: t.TempDir()}
	synctest.Test(t, func(t *testing.T) { r.person(&guest{cid: 3}) })
	if x, ok := checkOf(r, "logged in at boot"); !ok || !x.ok {
		t.Errorf("%+v", x)
	}
}

// systemd-bless-boot renames v2's kernel image once boot-complete.target is reached, when it gets
// to it: a rename that takes longer than a fixed wait is still v2 blessed.
func TestV2IsBlessedWhenBlessBootRan(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	v1, v2 := lifeVersions["v1"], lifeVersions["v2"]
	rebooted, complete, since := false, false, 0
	fg := &fakeGuest{}
	fg.fm = newFakeVM(t, func(script string) (string, int) {
		if strings.Contains(script, "systemctl reboot") {
			rebooted = true
		}
		if fg.down > 0 || strings.Contains(script, "systemctl reboot") || strings.Contains(script, "systemctl poweroff") {
			return fg.answer(script)
		}
		if complete {
			since++
		}
		blessed := since > 3
		switch {
		case strings.Contains(script, "os-release") && rebooted:
			return v2 + "\n", 0
		case strings.Contains(script, "os-release"):
			return v1 + "\n", 0
		case strings.Contains(script, "is-active boot-complete.target") && rebooted:
			complete = true
			return "active\n", 0
		case strings.Contains(script, "is-active systemd-bless-boot.service") && blessed:
			return "active\n", 0
		case strings.Contains(script, "is-active systemd-bless-boot.service"):
			return "inactive\n", 0
		case strings.Contains(script, "ls /boot/EFI/Linux/") && !rebooted:
			return "construct_" + v1 + ".efi\nconstruct_" + v2 + "+3.efi\n", 0
		case strings.Contains(script, "ls /boot/EFI/Linux/") && blessed:
			return "construct_" + v1 + ".efi\nconstruct_" + v2 + ".efi\n", 0
		case strings.Contains(script, "ls /boot/EFI/Linux/"):
			return "construct_" + v1 + ".efi\nconstruct_" + v2 + "+2-1.efi\n", 0
		}
		return fg.answer(script)
	})
	fg.fm.boots = true
	r := &report{dir: dir}
	synctest.Test(t, func(t *testing.T) {
		r.urlUpdate(fakeLifeRun(t, dir, lifeVersions), &updateCDN{url: "http://10.0.2.2:1"})
	})
	if x, ok := checkOf(r, "v2 is blessed"); !ok || !x.ok {
		t.Errorf("%+v", x)
	}
}

// promptGuest is a fakeGuest whose disk asks for a secret at a boot not handed the password's
// credential, as an installed machine's does: sshd stays silent until the secret is typed and
// Enter pressed - the key's PIN with a security key plugged in, the password otherwise.
type promptGuest struct {
	*fakeGuest
	// secret is what the running boot waits for, "" once it has it; typed are the secrets it took.
	secret, typing string
	asks           string
	typed          []string
	shots          []string
}

func newPromptGuest(t *testing.T, replies ...[2]string) *promptGuest {
	pg := &promptGuest{fakeGuest: &fakeGuest{replies: replies}}
	pg.fm = newFakeVM(t, pg.answer)
	pg.fm.boots = true
	pg.fm.started = func(args []string) {
		pg.asks = ""
		if !slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "cryptsetup.luks2-pin=") }) {
			pg.asks = lifecyclePassword
			if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "canokey,") }) {
				pg.asks = lifecycleKeyPIN
			}
		}
		pg.secret = pg.asks
	}
	pg.fm.sent = func(cmd map[string]any) {
		a, _ := cmd["arguments"].(map[string]any)
		switch cmd["execute"] {
		case "screendump":
			pg.shots = append(pg.shots, filepath.Base(a["filename"].(string)))
		case "send-key":
			key := a["keys"].([]any)[0].(map[string]any)["data"].(string)
			switch key {
			case "ret":
				if pg.secret != "" && pg.typing == pg.secret {
					pg.typed = append(pg.typed, pg.typing)
					pg.secret = ""
				}
				pg.typing = ""
			case "spc":
				pg.typing += " "
			default:
				pg.typing += key
			}
		}
	}
	return pg
}

func (pg *promptGuest) answer(script string) (string, int) {
	if strings.Contains(script, "systemctl poweroff") {
		return pg.fakeGuest.answer(script)
	}
	if pg.secret != "" {
		return connectionRefused, 255
	}
	if strings.Contains(script, "systemctl reboot") {
		pg.secret = pg.asks
	}
	return pg.fakeGuest.answer(script)
}

// A boot without the password's credential stops at the disk until its secret is typed, and the
// lifecycle sees it ask, shoots the screen, types the secret it asks for and sees the boot come up:
// the password at the first boot and at the boot without the splash, the key's PIN with the key.
func TestTheDiskAsksForItsSecretAndTakesIt(t *testing.T) {
	replies := [][2]string{
		{"os-release", lifeVersions["v1"] + "\n"},
		{"loginctl list-sessions", "session 2 " + lifecycleUser + " user yes \n"},
		{"is-active", "active\n"},
		{"/proc/cmdline", "quiet plymouth.enable=0 rd.plymouth=0\n"},
	}
	for _, s := range []struct {
		name   string
		run    func(r *report, l *lifeRun)
		checks []string
		typed  []string
		shots  []string
	}{
		{"first boot", func(r *report, l *lifeRun) {
			if _, err := r.firstBoot(l); err != nil {
				t.Error(err)
			}
		}, []string{"the disk asks for the password", "the password opens the disk", "the boot without the splash"},
			[]string{lifecyclePassword, lifecyclePassword},
			[]string{"password.png", "password-after-0.png", "password-after-7.png", "no-splash-password.png"}},
		{"security key", func(r *report, l *lifeRun) { r.securityKey(l.m, l.first, l.dir) },
			[]string{"the disk asks for the key's PIN", "the key's PIN and a touch open the disk"},
			[]string{lifecycleKeyPIN},
			[]string{"key-pin.png"}},
	} {
		t.Run(s.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			pg := newPromptGuest(t, replies...)
			l := fakeLifeRun(t, dir, lifeVersions)
			l.m.Credentials = []string{"cryptsetup.luks2-pin=" + lifecyclePassword}
			r := &report{dir: dir}
			synctest.Test(t, func(t *testing.T) { s.run(r, l) })
			for _, c := range s.checks {
				if x, ok := checkOf(r, c); !ok || !x.ok {
					t.Errorf("%s: %+v", c, x)
				}
			}
			if !slices.Equal(pg.typed, s.typed) {
				t.Errorf("typed %q, want %q", pg.typed, s.typed)
			}
			for _, shot := range s.shots {
				if !slices.Contains(pg.shots, shot) {
					t.Errorf("no %s in %v", shot, pg.shots)
				}
			}
		})
	}
}

// A factory reset ends at GNOME's Initial Setup, which GDM opens in a session of its own for the
// machine's new person; a machine that shows the old person's session has not reset.
func TestInitialSetupForTheNewPerson(t *testing.T) {
	for sessions, setup := range map[string]bool{
		"session c1 gdm greeter no \nsession c2 gnome-initial-setup user yes \n":  true,
		"session c1 gdm greeter no \nsession 2 " + lifecycleUser + " user yes \n": false,
	} {
		newFakeGuest(t, false, [2]string{"os-release", lifeVersions["v2"] + "\n"}, [2]string{"loginctl list-sessions", sessions})
		r := &report{dir: t.TempDir()}
		synctest.Test(t, func(t *testing.T) { r.factoryReset(&lifeRun{versions: lifeVersions}, &guest{cid: 3}) })
		if x, ok := checkOf(r, "initial setup for the new person"); !ok || x.ok != setup {
			t.Errorf("%q: %+v", sessions, x)
		}
	}
}

// What the person kept in /var and changed in /etc stays across an update and a rollback, and the
// ESP shows v2 counted once it is written and v3 marked bad once its tries are spent.
func TestKeptAndCountedAcrossUpdates(t *testing.T) {
	v1, v2, v3 := lifeVersions["v1"], lifeVersions["v2"], lifeVersions["v3"]
	for name, whole := range map[string]bool{"whole": true, "lost": false} {
		t.Run(name, func(t *testing.T) {
			kept, esp := "kept\nkept\n", "construct_"+v1+".efi\nconstruct_"+v2+"+3.efi\nconstruct_"+v3+"+0-3.efi\n"
			if !whole {
				kept, esp = "kept\ncat: /etc/construct-marker: No such file or directory\n", "construct_"+v1+".efi\nconstruct_"+v2+".efi\nconstruct_"+v3+".efi\n"
			}
			t.Chdir(t.TempDir())
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "v3.raw"), []byte("v3"), 0o644); err != nil {
				t.Fatal(err)
			}
			fg := newFakeGuest(t, false,
				[2]string{"os-release", v2 + "\n"},
				[2]string{"construct-update@", "Finished Update from the release on sda2.\n"},
				[2]string{"/proc/uptime", "1000.00\n"},
				[2]string{"ls /boot/EFI/Linux/", esp},
				[2]string{"marker", kept},
				[2]string{"is-active", "active\n"})
			fg.fm.boots = true
			r := &report{dir: dir}
			synctest.Test(t, func(t *testing.T) {
				l := fakeLifeRun(t, dir, lifeVersions)
				r.urlUpdate(l, &updateCDN{url: "http://10.0.2.2:1"})
				v, g, _, err := r.rollback(l)
				if err != nil || v == nil {
					t.Fatalf("rollback: %v", err)
				}
				powerOff(v, g)
			})
			for _, c := range []string{"kept across the update", "v2 is counted on the ESP", "v3 is marked bad", "kept across the rollback"} {
				if x, ok := checkOf(r, c); !ok || x.ok != whole {
					t.Errorf("%s: %+v", c, x)
				}
			}
		})
	}
}

// A build kept for the lifecycle is its stick and the one release task usb wrote: two releases in
// _output/release are no build's, and none is kept rather than the newest guessed.
func TestLifecycleKeepsTheOneRelease(t *testing.T) {
	for _, releases := range [][]string{{"20261004.1"}, {"20261004.1", "20261004.2"}} {
		t.Chdir(t.TempDir())
		if err := os.MkdirAll(filepath.Join(out, "usb"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, "usb", "disk.raw"), []byte("stick"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, v := range releases {
			if err := os.MkdirAll(releaseDir(v), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(releaseDir(v), "SHA256SUMS"), []byte(v), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		err := lifecycleRelease([]string{"v2"})
		dir := filepath.Join(out, "lifecycle")
		version, _ := os.ReadFile(filepath.Join(dir, "v2.version"))
		sums, _ := os.ReadFile(filepath.Join(dir, "v2.release", "SHA256SUMS"))
		stick, _ := os.ReadFile(filepath.Join(dir, "v2.raw"))
		if len(releases) == 1 && (err != nil || strings.TrimSpace(string(version)) != releases[0] || string(sums) != releases[0] || string(stick) != "stick") {
			t.Errorf("one release: %v, version %q, SHA256SUMS %q, stick %q", err, version, sums, stick)
		}
		if len(releases) > 1 && (err == nil || len(version)+len(sums)+len(stick) > 0) {
			t.Errorf("two releases kept: %v, version %q", err, version)
		}
	}
}

// The forged sticks are refused in one boot: the first plugged in at boot, as a stick left in the
// machine is, and the others into the running machine one after another, each pulled out once it
// was refused - and each refusal read from its own stick's unit, not from the one before it.
func TestForgedSticksAreRefusedInOneBoot(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	forgedSticks(t, dir)
	sg := newStickGuest(t, pullRefusals,
		[2]string{"os-release", lifeVersions["v1"] + "\n"},
		[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v1"] + ".efi\n"})
	r := &report{dir: dir}
	synctest.Test(t, func(t *testing.T) {
		if _, err := r.refuseForged(fakeLifeRun(t, dir, lifeVersions)); err != nil {
			t.Error(err)
		}
	})
	if n := len(sg.fm.starts); n != 1 {
		t.Errorf("%d boots", n)
	}
	var plugged, pulled []string
	for _, c := range sg.fm.executed("device_add") {
		plugged = append(plugged, filepath.Base(sg.nodes[c["arguments"].(map[string]any)["drive"].(string)]))
	}
	for _, c := range sg.fm.executed("device_del") {
		pulled = append(pulled, c["arguments"].(map[string]any)["id"].(string))
	}
	if want := []string{"v2-badsig.raw", "v2-sums.raw", "v2-uki.raw"}; !slices.Equal(plugged, want) {
		t.Errorf("plugged in %v, want %v", plugged, want)
	}
	if len(pulled) != len(plugged) {
		t.Errorf("pulled out %v", pulled)
	}
	for forgery := range pullRefusals {
		if x, ok := checkOf(r, "refuse a stick: "+forgery); !ok || !x.ok {
			t.Errorf("%+v", x)
		}
	}
}
