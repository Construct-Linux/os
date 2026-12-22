package main

import (
	"cmp"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/qemu"
)

// fakeGuest is a machine's shell as the lifecycle's steps see it: a command is answered by the
// first reply whose pattern it contains, and nothing otherwise; one that contains a pattern of
// lost gets no answer, ssh's connection lost while it ran. A restart asked of it - a reboot, a
// factory reset, a power off - takes it away for a few commands, unless stuck, as a machine that
// never restarted; a power off ends its QEMU.
//
// Its time is the synctest bubble's its step runs in (bubble): a machine given restart is away
// that long at each restart, and that long after its QEMU starts, as a machine takes to boot, and
// what it does a while into a boot - a unit that comes up, an update that ends - it does then.
type fakeGuest struct {
	fm      *fakeVM
	replies [][2]string
	lost    []string
	stuck   bool
	down    int
	// downFor is how many commands a restart takes the machine away for, without restart; 3 when 0.
	downFor int
	// failing are patterns whose command exits 1, its output given all the same.
	failing []string
	// dynamic, when set, answers a command before replies do, for what the machine's own history
	// decides: false leaves the command to them.
	dynamic func(script string) (string, bool)
	// slow are answers a boot gives only once it has been up their while.
	slow []slowReply
	// restart is how long a restart or a boot takes on the clock, in place of three commands, and
	// stopping how long the machine still answers once a restart was asked. With restart,
	// /proc/uptime counts from the boot.
	restart, stopping time.Duration
	// boots are the releases the machine runs, one a boot - the first until a restart, the last
	// for good - as os-release says. One with up goes down by itself once up that long, as a
	// release whose desktop never comes up is restarted.
	boots []fakeBoot

	// now is the bubble's clock, which only the bubble can read: bubble keeps it here.
	now atomic.Int64
	// Where the machine is on it: the boot it runs and when that boot came up, when a restart
	// takes it down and when it comes back, and the QEMUs it has seen start.
	boot                 int
	bootAt, stopAt, upAt int64
	starts               int
	// instant is the clock at the last command, and asked how many came at it.
	instant int64
	asked   int
	// offPending is a power-off asked before its QEMU was seen to run, which ends it once it is.
	offPending bool
}

// slowReply is before, the answer to a command containing pattern until the boot has been up for
// after.
type slowReply struct {
	pattern string
	after   time.Duration
	before  string
}

// fakeBoot is a release a machine boots, and how long it stays up, when it goes down by itself.
type fakeBoot struct {
	version string
	up      time.Duration
}

// spinCommands is how many commands the machine takes while the clock stands still before it
// calls the step a wait that never sleeps: such a wait asks for ever, and the bubble's clock never
// moves for it to end. A step asks a few dozen between its sleeps.
const spinCommands = 400

// guard puts answer behind the machine's clock: what a QEMU that started does, and the end of a
// step that asks without ever sleeping, which fails the test where it would hang.
func (fg *fakeGuest) guard(answer func(string) (string, int)) func(string) (string, int) {
	return func(script string) (string, int) {
		now := fg.now.Load()
		if now != fg.instant {
			fg.instant, fg.asked = now, 0
		}
		if fg.asked++; fg.asked > spinCommands {
			panic(fmt.Sprintf("the machine took %d commands with the clock standing still, the last %q: a wait that never sleeps", spinCommands, script))
		}
		if fg.bootAt == 0 {
			fg.bootAt = now
		}
		if n := len(fg.fm.starts); n != fg.starts {
			fg.starts, fg.bootAt = n, now
			if fg.restart > 0 {
				fg.upAt, fg.stopAt = now+int64(fg.restart), 0
			}
		}
		return answer(script)
	}
}

// clockTick is how often the machine hears the bubble's time: finer than any wait it is to tell
// from none, the half second between a boot's screens the finest.
const clockTick = 250 * time.Millisecond

// bubble runs f in a synctest bubble whose clock the machine reads: a goroutine of the bubble
// tells it the time every clockTick on that clock, which moves only while the step sleeps.
func (fg *fakeGuest) bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		fg.now.Store(time.Now().UnixNano())
		go func() {
			tick := time.NewTicker(clockTick)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case now := <-tick.C:
					fg.now.Store(now.UnixNano())
				}
			}
		}()
		defer close(done)
		f(t)
	})
}

// away moves the machine along its clock to now - a restart going down, a boot coming up, one
// that goes down by itself - and says whether it is down.
func (fg *fakeGuest) away(now int64) bool {
	if fg.restart == 0 {
		return false
	}
	for {
		switch {
		case fg.stopAt != 0 && now >= fg.stopAt:
			fg.upAt, fg.stopAt = fg.stopAt+int64(fg.restart), 0
			fg.boot = min(fg.boot+1, max(len(fg.boots)-1, 0))
		case fg.upAt != 0 && now >= fg.upAt:
			fg.bootAt, fg.upAt = fg.upAt, 0
		case fg.upAt == 0 && fg.stopAt == 0 && len(fg.boots) > 0 && fg.boots[fg.boot].up > 0:
			if fg.stopAt = fg.bootAt + int64(fg.boots[fg.boot].up); now < fg.stopAt {
				return false
			}
		default:
			return fg.upAt != 0
		}
	}
}

func (fg *fakeGuest) answer(script string) (string, int) {
	now := fg.now.Load()
	if strings.Contains(script, "systemctl poweroff") {
		fg.offPending = fg.fm.running == nil
		fg.fm.powerOff()
		return "", 0
	}
	if fg.down > 0 {
		fg.down--
		return connectionRefused, 255
	}
	if fg.away(now) {
		return connectionRefused, 255
	}
	for _, l := range fg.lost {
		if strings.Contains(script, l) {
			return "Timeout, server UNKNOWN not responding.", 255
		}
	}
	if !fg.stuck && (strings.Contains(script, "systemctl reboot") || strings.Contains(script, "factory-reset.target")) {
		switch {
		case fg.restart == 0:
			fg.down, fg.bootAt = cmp.Or(fg.downFor, 3), now
			fg.boot = min(fg.boot+1, max(len(fg.boots)-1, 0))
		case fg.upAt == 0 && (fg.stopAt == 0 || fg.stopAt > now+int64(fg.stopping)):
			fg.stopAt = now + int64(fg.stopping)
		}
		return "", 0
	}
	if len(fg.boots) > 0 && strings.Contains(script, "os-release") {
		return fg.boots[fg.boot].version + "\n", 0
	}
	if fg.restart > 0 && strings.Contains(script, "/proc/uptime") {
		return fmt.Sprintf("%.2f\n", time.Duration(now-fg.bootAt).Seconds()), 0
	}
	code := 0
	if slices.ContainsFunc(fg.failing, func(p string) bool { return strings.Contains(script, p) }) {
		code = 1
	}
	if fg.dynamic != nil {
		if out, ok := fg.dynamic(script); ok {
			return out, code
		}
	}
	for _, s := range fg.slow {
		if strings.Contains(script, s.pattern) && time.Duration(now-fg.bootAt) < s.after {
			return s.before, code
		}
	}
	for _, r := range fg.replies {
		if strings.Contains(script, r[0]) {
			return r[1], code
		}
	}
	return "", code
}

// newFakeGuest is a fakeGuest on a fakeVM of its own.
func newFakeGuest(t *testing.T, stuck bool, replies ...[2]string) *fakeGuest {
	fg := &fakeGuest{stuck: stuck, replies: replies}
	fg.fm = newLifeVM(t, fg.guard(fg.answer))
	return fg
}

// newLifeVM is a fakeVM whose QEMU, as QEMU does, has its QMP socket up as it starts: its
// launcher ends only once the socket is there. The bubble's clock waits for it, as qemu.VM waits
// for the launcher on a goroutine of the bubble, so no wait of a step - the one for a disk that
// asks for its secret, say - ends before the machine's screen and keyboard are there to use.
func newLifeVM(t *testing.T, guest func(string) (string, int)) *fakeVM {
	fm := newFakeVM(t, guest)
	qemu := "#!/bin/sh\n[ \"$*\" = \"-device help\" ] && FAKE_AS=qemu exec \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\"\n" +
		"FAKE_AS=qemu \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\" </dev/null >/dev/null 2>&1 &\n" +
		"sock= prev=\nfor a in \"$@\"; do [ \"$prev\" = -qmp ] && sock=${a#unix:} && sock=${sock%%,*}; prev=$a; done\n" +
		"i=0\nwhile [ ! -S \"$sock\" ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done\n" +
		"[ -e \"${0%/*}/cut\" ] && exit 9\nexit 0\n"
	if err := os.WriteFile(filepath.Join(fm.bin, "qemu-system-x86_64"), []byte(qemu), 0o755); err != nil {
		t.Fatal(err)
	}
	return fm
}

// screendumpFile writes the file a screendump asks for, a PNG, as QEMU does: a step's v.PNG finds it.
func screendumpFile(cmd map[string]any) {
	if cmd["execute"] != "screendump" {
		return
	}
	a, _ := cmd["arguments"].(map[string]any)
	f, err := os.Create(a["filename"].(string))
	if err != nil {
		return
	}
	defer f.Close()
	_ = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 1, 1)))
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
			fg := newFakeGuest(t, stuck,
				[2]string{"os-release", lifeVersions["v2"] + "\n"},
				[2]string{"ls /var/home/", "cat: /etc/construct-marker: No such file or directory\n"},
				[2]string{"loginctl list-sessions", "session c2 gnome-initial-setup user yes \n"})
			r := &report{dir: t.TempDir()}
			fg.bubble(t, func(t *testing.T) {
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
	// v2 is back at once after the reboot: the update that never ended is what this is about.
	fg := newFakeGuest(t, false, [2]string{"os-release", lifeVersions["v2"] + "\n"}, [2]string{"/proc/uptime", "1000.00\n"})
	fg.fm.boots = true
	r := &report{dir: dir}
	fg.bubble(t, func(t *testing.T) {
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
			sg.bubble(t, func(t *testing.T) {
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
			fg.bubble(t, func(t *testing.T) {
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
	// takes is how long a stick's unit runs: what it says after the manifest it says that long
	// after the stick was plugged in.
	takes   time.Duration
	journal []journalLine
	nodes   map[string]string
}

// journalLine is a line of the journal, and when it was written.
type journalLine struct {
	at   int64
	line string
}

func newStickGuest(t *testing.T, refusals map[string]string, replies ...[2]string) *stickGuest {
	sg := &stickGuest{fakeGuest: &fakeGuest{replies: replies}, refusals: refusals, nodes: map[string]string{}}
	sg.fm = newLifeVM(t, sg.guard(sg.answer))
	sg.fm.boots = true
	sg.fm.started = func(args []string) {
		if sg.offPending {
			sg.offPending = false
			defer sg.fm.powerOff()
		}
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
	at := sg.now.Load()
	log := func(when int64, lines ...string) {
		for _, l := range lines {
			sg.journal = append(sg.journal, journalLine{when, l})
		}
	}
	log(at, "Starting "+unit+"...", "\u2935\ufe0f Acquiring manifest file file:///run/construct/update/SHA256SUMS\u2026")
	at += int64(sg.takes)
	_, forgery, forged := strings.Cut(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), "-")
	if !forged {
		log(at, "Finished "+unit+".")
		return
	}
	log(at, strings.Split(sg.refusals[forgery], "\n")...)
	log(at, "(sd-pull) failed with exit status 1.",
		"construct-update@sda2.service: Main process exited, code=exited, status=1/FAILURE",
		"construct-update@sda2.service: Failed with result 'exit-code'.",
		"Failed to start "+unit+".")
}

func (sg *stickGuest) answer(script string) (string, int) {
	if strings.Contains(script, "construct-update@") && !slices.ContainsFunc(sg.lost, func(l string) bool { return strings.Contains(script, l) }) {
		var said []string
		for _, l := range sg.journal {
			if l.at <= sg.now.Load() {
				said = append(said, l.line)
			}
		}
		return strings.Join(said, "\n") + "\n", 0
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
				sg.bubble(t, func(t *testing.T) { s.run(r, fakeLifeRun(t, dir, lifeVersions)) })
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
		fg := newFakeGuest(t, false, [2]string{"sudo -n true", out})
		r := &report{dir: t.TempDir()}
		fg.bubble(t, func(t *testing.T) { r.person(&guest{cid: 3}) })
		if x, ok := checkOf(r, "sudo asks for the password"); !ok || x.ok != asks {
			t.Errorf("%q: %+v", out, x)
		}
	}
}

// A forged stick is refused for what it forges: one refused in another forgery's words was refused
// for something else, and says nothing of the check its forgery is there to try. The check says
// the line that refused it, or else what systemd-pull said last.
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
			sg := newStickGuest(t, refusals,
				[2]string{"os-release", lifeVersions["v1"] + "\n"},
				[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v1"] + ".efi\n"})
			r := &report{dir: dir}
			sg.bubble(t, func(t *testing.T) {
				if _, err := r.refuseForged(fakeLifeRun(t, dir, lifeVersions)); err != nil {
					t.Error(err)
				}
			})
			for _, f := range forgeries {
				said := append(append([]string{"\u2935\ufe0f Acquiring manifest file file:///run/construct/update/SHA256SUMS\u2026"},
					strings.Split(refusals[f.name], "\n")...), "(sd-pull) failed with exit status 1.")
				why := oneLine(strings.Join(said[len(said)-3:], " "))
				if name == "own" {
					why = said[slices.IndexFunc(said, func(l string) bool { return strings.Contains(l, f.refusal) })]
				}
				want := "Failed to start Update from the release on sda2.: " + why + "; ESP: "
				if x, ok := checkOf(r, "refuse a stick: "+f.name); !ok || x.ok != (name == "own") || !strings.HasPrefix(x.detail, want) {
					t.Errorf("%+v, want %q", x, want)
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
	fg.fm = newLifeVM(t, fg.guard(func(script string) (string, int) {
		if !strings.Contains(script, "loginctl list-sessions") {
			return fg.answer(script)
		}
		if looks++; looks == 1 {
			return "", 0
		}
		return "session 2 " + lifecycleUser + " user yes \nsession c1 gdm greeter no \n", 0
	}))
	r := &report{dir: t.TempDir()}
	fg.bubble(t, func(t *testing.T) { r.person(&guest{cid: 3}) })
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
	fg.fm = newLifeVM(t, fg.guard(func(script string) (string, int) {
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
	}))
	fg.fm.boots = true
	r := &report{dir: dir}
	fg.bubble(t, func(t *testing.T) {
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
	// shotAt is when each of shots was taken, on the bubble's clock.
	shotAt []int64
}

func newPromptGuest(t *testing.T, replies ...[2]string) *promptGuest {
	pg := &promptGuest{fakeGuest: &fakeGuest{replies: replies}}
	pg.fm = newLifeVM(t, pg.guard(pg.answer))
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
			pg.shotAt = append(pg.shotAt, pg.now.Load())
			screendumpFile(cmd)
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
			pg.bubble(t, func(t *testing.T) { s.run(r, l) })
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
			// The screens after the password are half a second apart, as the outro takes its time.
			for i := 1; i < len(pg.shots); i++ {
				if strings.Contains(pg.shots[i], "-after-") && strings.Contains(pg.shots[i-1], "-after-") && time.Duration(pg.shotAt[i]-pg.shotAt[i-1]) < clockTick {
					t.Errorf("%s %v after %s", pg.shots[i], time.Duration(pg.shotAt[i]-pg.shotAt[i-1]), pg.shots[i-1])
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
		fg := newFakeGuest(t, false, [2]string{"os-release", lifeVersions["v2"] + "\n"}, [2]string{"loginctl list-sessions", sessions})
		r := &report{dir: t.TempDir()}
		fg.bubble(t, func(t *testing.T) { r.factoryReset(&lifeRun{versions: lifeVersions}, &guest{cid: 3}) })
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
			fg.bubble(t, func(t *testing.T) {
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
		// A name that is none of the lifecycle's releases is no stick it plugs in.
		if err := lifecycleRelease([]string{"v4"}); err == nil {
			t.Error("kept as v4")
		}
		if _, err := os.Stat(filepath.Join(dir, "v4.raw")); err == nil {
			t.Error("v4.raw kept")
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
	sg.bubble(t, func(t *testing.T) {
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

// installRecordsOut is what a working install leaves for the lifecycle to read: the installer's
// command, construct install's records up to its done with the recovery key, and a program's words
// on its standard error after them.
var installRecordsOut = strings.Join([]string{
	`["pkexec","construct","install","--json"]`,
	`{"level":"INFO","msg":"writing the partition table","step":"table"}`,
	`{"level":"INFO","msg":"progress","step":"slot-a","file":"root","percent":100}`,
	`{"level":"INFO","msg":"done","step":"done","recovery_key":"abcd-efgh"}`,
	"mke2fs 1.47.2 (1-Jan-2025)",
}, "\n") + "\n"

// cryptFlagsOut is the flags crypttab gives /var's mapping, as cryptsetup status shows them.
const cryptFlagsOut = "discards no_read_workqueue no_write_workqueue\n"

// lifeStep is a step of the lifecycle on a machine that works: the machine, with what the step
// plugs in beside it in dir, the step, and the checks of its own that such a machine passes.
type lifeStep struct {
	machine func(t *testing.T, dir string) *fakeGuest
	run     func(t *testing.T, r *report, l *lifeRun)
	checks  []string
}

var lifeSteps = map[string]lifeStep{
	"install": {func(t *testing.T, dir string) *fakeGuest {
		writeLifeFile(t, dir, "v1.raw")
		fg := newFakeGuest(t, false,
			[2]string{"org.gnome.Shell.Eval", "(true, 'true')\n"},
			[2]string{"install.rc", "0\n"},
			[2]string{"install.argv", installRecordsOut})
		fg.fm.boots, fg.fm.sent, fg.restart = true, screendumpFile, 30*time.Second
		// The shell starts a minute into the live session's boot, and the install takes minutes.
		fg.slow = []slowReply{{"org.gnome.Shell.Eval", time.Minute, "(true, 'false')\n"}, {"install.rc", 4 * time.Minute, ""}}
		return fg
	}, func(t *testing.T, r *report, l *lifeRun) {
		if _, err := r.install(l); err != nil {
			t.Error(err)
		}
	}, []string{"install", "a recovery key is shown", "the live session powers off"}},

	"first boot": {func(t *testing.T, dir string) *fakeGuest {
		v1 := lifeVersions["v1"]
		pg := newPromptGuest(t,
			[2]string{"os-release", v1 + "\n"},
			[2]string{`$2=="/var"`, "/dev/mapper/var\n  type:    LUKS2\n  device:  /dev/nvme0n1p6\n"},
			[2]string{"flags: *//p", cryptFlagsOut},
			[2]string{"systemd-cryptenroll /dev/nvme0n1p6", "SLOT TYPE\n   0 password\n   1 recovery\n   2 tpm2\n"},
			[2]string{"/etc/locale.conf", "LANG=es_ES.UTF-8\nKEYMAP=es\nXKBLAYOUT=es\nconstruct.plymouth.cred\nconstruct.vconsole.cred\nFinished Boot screen language.\n"},
			[2]string{"grep -iE 'unseal", "active\n"},
			// A session that ended between its listing and its show prints no user.
			[2]string{"loginctl list-sessions", "session c3 \nsession 2 " + lifecycleUser + " user yes \n"},
			[2]string{"hostnamectl hostname", lifecycleHostname + "\n"},
			[2]string{"secret-tool", "kept\n"},
			[2]string{"sudo -n true", "sudo: a password is required\nrc=1\n"},
			[2]string{"id -u 2>&1; echo rc", "0\nrc=0\n"},
			[2]string{"-- passwd", "passwd: password updated successfully\nrc=0\n"},
			[2]string{"getent shadow root", "*\n"},
			[2]string{"is-active boot-complete.target", "active\n"},
			[2]string{"/proc/cmdline", "quiet plymouth.enable=0 rd.plymouth=0\n"})
		pg.restart = 20 * time.Second
		pg.slow = []slowReply{{"is-active boot-complete.target", time.Minute, "activating\n"}}
		return pg.fakeGuest
	}, func(t *testing.T, r *report, l *lifeRun) {
		if _, err := r.firstBoot(l); err != nil {
			t.Error(err)
		}
	}, []string{"the disk asks for the password", "the password opens the disk", "boot the disk", "/var on the disk, encrypted",
		"/var's mapping has crypttab's flags", "the TPM, the password and the recovery key open it",
		"the person's language and keyboard, at boot too", "the TPM unlocked it", "keep a file in /var and one in /etc",
		"logged in at boot", "the computer's name", "the login keyring is open", "sudo asks for the password",
		"sudo takes the password", "the person changes their password", "sudo takes the new password", "root has no password",
		"v1 comes up", "the boot without the splash", "the TPM unlocked it without the splash", "v1 powers off"}},

	"security key": {func(t *testing.T, dir string) *fakeGuest {
		pg := newPromptGuest(t,
			[2]string{"construct key add", "options: rk, up, clientPin, credMgmt\nSLOT TYPE\n   0 password\n   1 recovery\n   2 tpm2\n   3 fido2\n" +
				"YubiKey\t" + lifecycleUser + "\topens the disk\n"},
			[2]string{"echo wrong | sudo", "rc=0\n"},
			[2]string{"pkexec /usr/bin/id", "\x1b[0m0\r\nrc=0\naccepted=1\n-rwxr-xr-x\n"},
			[2]string{"ssh-keygen", "rc=0\nsk-ssh-ed25519@openssh.com AAAAGnNr\n"},
			[2]string{"systemctl is-active systemd-cryptsetup@var.service; journalctl -b -q", "active\nend\n"},
			[2]string{"-p err; echo end", "end\n"},
			[2]string{"flags: *//p", cryptFlagsOut},
			[2]string{"loginctl list-sessions", "session 2 " + lifecycleUser + " user yes \n"},
			[2]string{"secret-tool", "kept\n"},
			[2]string{"-t sudo; echo end", "rc=0\nend\n"})
		pg.restart = 20 * time.Second
		// GDM logs the person in a minute into the boot, and their keyring opens with it.
		pg.slow = []slowReply{{"loginctl list-sessions", time.Minute, ""}, {"secret-tool", time.Minute, "secret-tool: Cannot create an item in a locked collection\n"}}
		return pg.fakeGuest
	}, func(t *testing.T, r *report, l *lifeRun) {
		r.securityKey(l.m, l.first, l.dir)
	}, []string{"enroll a security key", "the key's touch is sudo's password", "the key's touch is polkit's password",
		"an SSH key on the security key", "v1 powers off after the key's enrolment", "the disk asks for the key's PIN",
		"the key's PIN and a touch open the disk", "no error opening it with the key", "the key's mapping has crypttab's flags",
		"the login keyring is open after the key", "v1 powers off after opening with the key", "the password opens it without the key",
		"sudo takes the password without the key", "polkit takes the password without the key", "v1 powers off after opening with the password"}},

	"forged sticks": {func(t *testing.T, dir string) *fakeGuest {
		forgedSticks(t, dir)
		sg := newStickGuest(t, pullRefusals,
			[2]string{"os-release", lifeVersions["v1"] + "\n"},
			[2]string{"ls /boot/EFI/Linux/", "construct_" + lifeVersions["v1"] + ".efi\n"})
		sg.takes = 30 * time.Second
		return sg.fakeGuest
	}, func(t *testing.T, r *report, l *lifeRun) {
		if _, err := r.refuseForged(l); err != nil {
			t.Error(err)
		}
	}, []string{"refuse a stick: unsigned", "refuse a stick: badsig", "refuse a stick: sums", "refuse a stick: uki",
		"v1 powers off with the forged sticks in"}},

	"URL update": {func(t *testing.T, dir string) *fakeGuest {
		v1, v2 := lifeVersions["v1"], lifeVersions["v2"]
		fg := newFakeGuest(t, false,
			[2]string{"construct channel testing", "following testing\ntesting (of stable, testing)\n"},
			[2]string{"construct channel stable", ""},
			[2]string{"construct channel", "testing (of stable, testing)\n"},
			[2]string{"systemd-sysupdate --no-pager list", "VERSION    INSTALLED AVAILABLE ASSESSMENT\n" + v1 + " current\n"},
			[2]string{"cat /run/construct/reboot-required", v2 + "\n"},
			[2]string{"is-failed construct-reboot-notice.path", "active\n1\n"},
			[2]string{"cat /var/home", "kept\nkept\n"},
			[2]string{"recovery complete", "0\n"},
			[2]string{"is-active", "active\n"})
		fg.fm.boots, fg.restart, fg.boots = true, 40*time.Second, []fakeBoot{{version: v1}, {version: v2}}
		fg.slow = []slowReply{{"is-active boot-complete.target", time.Minute, "activating\n"}}
		// The ESP has v2, counted, once testing's update ran, and blessed once v2 booted.
		updated := false
		fg.dynamic = func(script string) (string, bool) {
			esp := strings.Contains(script, "ls /boot/EFI/Linux/")
			switch {
			case script == "systemctl start construct-update.service":
				updated = true
				return "", true
			case esp && fg.boot > 0:
				return "construct_" + v1 + ".efi\nconstruct_" + v2 + ".efi\n", true
			case esp && updated:
				return "construct_" + v1 + ".efi\nconstruct_" + v2 + "+3.efi\n", true
			case esp:
				return "construct_" + v1 + ".efi\n", true
			}
			return "", false
		}
		return fg
	}, func(t *testing.T, r *report, l *lifeRun) {
		cdn := &updateCDN{url: "http://10.0.2.2:1"}
		// The machine fetched v2's three files, each through a redirect.
		cdn.redirects.Store(3)
		r.urlUpdate(l, cdn)
	}, []string{"point the channels at the test CDN", "testing is the default", "stable has nothing newer",
		"GNOME Software's updates follow stable", "follow testing", "v2 downloads from testing", "its files came through redirects",
		"v2 is counted on the ESP", "the person is told to reboot", "the reboot notice is shown once", "reboot into v2",
		"kept across the update", "the reboot left /var clean", "v2 comes up", "v2 is blessed", "v2 powers off"}},

	"rollback": {func(t *testing.T, dir string) *fakeGuest {
		writeLifeFile(t, dir, "v3.raw")
		v2, v3 := lifeVersions["v2"], lifeVersions["v3"]
		fg := newFakeGuest(t, false,
			[2]string{"construct-update@", "Finished Update from the release on sda2.\n"},
			[2]string{"ls /boot/EFI/Linux/", "construct_" + v2 + ".efi\nconstruct_" + v3 + "+0-3.efi\n"},
			[2]string{"cat /var/home", "kept\nkept\n"})
		fg.fm.boots, fg.restart = true, 30*time.Second
		// v3 answers at each of its three tries, which end a minute in, before v2 comes back.
		fg.boots = []fakeBoot{{version: v2}, {v3, time.Minute}, {v3, time.Minute}, {v3, time.Minute}, {version: v2}}
		fg.slow = []slowReply{{"construct-update@", 2 * time.Minute, ""}}
		return fg
	}, func(t *testing.T, r *report, l *lifeRun) {
		v, g, _, err := r.rollback(l)
		if err != nil {
			t.Error(err)
		}
		if v != nil {
			_ = powerOff(v, g)
		}
	}, []string{"v3's stick updates", "v3 rolls back to v2", "v3 is marked bad", "kept across the rollback"}},

	"factory reset": {func(t *testing.T, dir string) *fakeGuest {
		fg := newFakeGuest(t, false,
			[2]string{"ls /var/home/", "cat: /etc/construct-marker: No such file or directory\n"},
			[2]string{"loginctl list-sessions", "session c1 gdm greeter no \nsession c2 gnome-initial-setup user yes \n"})
		fg.boots, fg.restart, fg.stopping = []fakeBoot{{version: lifeVersions["v2"]}}, time.Minute, 5*time.Second
		fg.slow = []slowReply{{"loginctl list-sessions", time.Minute, "session c1 gdm greeter no \n"}}
		return fg
	}, func(t *testing.T, r *report, l *lifeRun) {
		r.factoryReset(l, &guest{cid: 3})
	}, []string{"factory reset reboots", "factory reset forgets the person", "initial setup for the new person"}},
}

// writeLifeFile writes a stick's image, name, into dir.
func writeLifeFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runLifeStep runs the step on its machine, changed by fault first, in a directory of its own, and
// answers the report and the directory.
func runLifeStep(t *testing.T, s lifeStep, fault func(fg *fakeGuest)) (*report, string) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	fg := s.machine(t, dir)
	fault(fg)
	r := &report{dir: dir}
	fg.bubble(t, func(t *testing.T) {
		l := fakeLifeRun(t, dir, lifeVersions)
		l.m.Credentials = []string{"cryptsetup.luks2-pin=" + lifecyclePassword}
		s.run(t, r, l)
	})
	return r, dir
}

// A machine that works passes every check of every step: units that come up a while into a boot,
// a boot that takes its time, an install that takes minutes, an update that ends when it ends.
func TestAWorkingMachinePassesEveryCheck(t *testing.T) {
	for name, s := range lifeSteps {
		t.Run(name, func(t *testing.T) {
			r, _ := runLifeStep(t, s, func(*fakeGuest) {})
			for _, c := range s.checks {
				if x, ok := checkOf(r, c); !ok || !x.ok {
					t.Errorf("%s: %+v, in the report: %v", c, x, ok)
				}
			}
		})
	}
}

// Each check fails on the answer that says what it checks is not so, the rest of the machine
// working: a command that failed though it printed what passes, a word missing among those that
// must all be there.
func TestEachCheckFailsOnTheAnswerThatBreaksIt(t *testing.T) {
	withoutDone := strings.Replace(installRecordsOut, `"step":"done"`, `"step":"boot-entry"`, 1)
	noKey := strings.Replace(installRecordsOut, `"recovery_key":"abcd-efgh"`, `"recovery_key":""`, 1)
	for _, f := range []struct {
		step, check string
		replies     [][2]string
		failing     []string
		boots       []fakeBoot
		// shot is the screen the step keeps of the failure, for a person to see why.
		shot string
	}{
		{step: "install", check: "install", replies: [][2]string{{"install.argv", withoutDone}}},
		{step: "install", check: "install", replies: [][2]string{{"install.rc", "1\n"}}, shot: "install.png"},
		{step: "install", check: "a recovery key is shown", replies: [][2]string{{"install.argv", noKey}}},
		{step: "first boot", check: "/var on the disk, encrypted", replies: [][2]string{{`$2=="/var"`, "/dev/dm-0\n  type:    LUKS2\n  device:  /dev/nvme0n1p6\n"}}},
		{step: "first boot", check: "the TPM, the password and the recovery key open it", replies: [][2]string{{"systemd-cryptenroll", "SLOT TYPE\n   0 password\n   1 recovery\n"}}},
		{step: "first boot", check: "the person's language and keyboard, at boot too", replies: [][2]string{{"/etc/locale.conf",
			"LANG=C.UTF-8\nKEYMAP=es\nXKBLAYOUT=es\nconstruct.plymouth.cred\nconstruct.vconsole.cred\nFinished Boot screen language.\n"}}},
		{step: "first boot", check: "logged in at boot", replies: [][2]string{{"loginctl list-sessions", "session 2 " + lifecycleUser + " user yes \nsession c1 live user no \n"}}},
		{step: "first boot", check: "the person changes their password", failing: []string{"-- passwd"}},
		{step: "security key", check: "enroll a security key", failing: []string{"construct key add"}},
		{step: "security key", check: "the key's touch is sudo's password", failing: []string{"echo wrong | sudo"}},
		{step: "security key", check: "an SSH key on the security key", failing: []string{"ssh-keygen"}},
		{step: "security key", check: "sudo takes the password without the key", replies: [][2]string{{"-t sudo; echo end", "sudo: 1 incorrect password attempt\nrc=1\nend\n"}}},
		{step: "URL update", check: "testing is the default", failing: []string{"construct channel"}},
		{step: "URL update", check: "GNOME Software's updates follow stable", failing: []string{"systemd-sysupdate --no-pager list"}},
		{step: "URL update", check: "follow testing", failing: []string{"construct channel testing"}},
		// A v2 that goes down again a few seconds in has not taken over: v3 comes back after it.
		{step: "rollback", check: "v3 rolls back to v2", boots: []fakeBoot{{version: lifeVersions["v2"]}, {lifeVersions["v2"], 10 * time.Second}, {version: lifeVersions["v3"]}}},
	} {
		// Its directory is named after it, and a comma would end the QMP socket's path in QEMU's -qmp.
		t.Run(strings.ReplaceAll(f.step+": "+f.check, ",", ""), func(t *testing.T) {
			r, dir := runLifeStep(t, lifeSteps[f.step], func(fg *fakeGuest) {
				fg.replies = append(slices.Clone(f.replies), fg.replies...)
				fg.failing = append(fg.failing, f.failing...)
				if f.boots != nil {
					fg.boots = f.boots
				}
			})
			if x, ok := checkOf(r, f.check); !ok || x.ok {
				t.Errorf("%+v, in the report: %v", x, ok)
			}
			if f.shot != "" {
				if _, err := os.Stat(filepath.Join(dir, f.shot)); err != nil {
					t.Errorf("the screen at the failure: %v", err)
				}
			}
		})
	}
}

// v3 rolls back when v2 is back for good, and the lifecycle sees it then: not at the end of the
// longest a rollback may take.
func TestARollbackIsSeenWhenV2IsBack(t *testing.T) {
	r, _ := runLifeStep(t, lifeSteps["rollback"], func(*fakeGuest) {})
	// v2 is back after three tries of v3, a minute each and the restarts between.
	if x, ok := checkOf(r, "v3 rolls back to v2"); !ok || !x.ok || x.took > 10*time.Minute {
		t.Errorf("%+v, in the report: %v", x, ok)
	}
}

// The boot without the splash is a boot that asks for the password at its text prompt: one that
// came up without asking did not open the disk there, whatever its command line says.
func TestTheBootWithoutTheSplashAsksForThePassword(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	fg := newFakeGuest(t, false, [2]string{"/proc/cmdline", "quiet plymouth.enable=0 rd.plymouth=0\n"}, [2]string{"grep -iE 'unseal", "active\n"})
	fg.fm.boots, fg.fm.sent = true, screendumpFile
	r := &report{dir: dir}
	fg.bubble(t, func(t *testing.T) {
		v, err := fakeLifeRun(t, dir, lifeVersions).m.Start()
		if err != nil {
			t.Fatal(err)
		}
		g := &guest{cid: v.CID}
		r.noSplash(v, g, dir, "construct_"+lifeVersions["v1"]+".efi")
		_ = powerOff(v, g)
	})
	if x, ok := checkOf(r, "the boot without the splash"); !ok || x.ok {
		t.Errorf("%+v, in the report: %v", x, ok)
	}
}

// An update that finished refused nothing, whatever it logged on its way.
func TestAnUpdateThatFinishedRefusedNothing(t *testing.T) {
	ends := updateEnds("Starting Update from the release on sda2...\nDOWNLOAD INVALID: Signature verification failed.\nFinished Update from the release on sda2.\n")
	if len(ends) != 1 {
		t.Fatalf("%d ends", len(ends))
	}
	if why := ends[0].refusal("Signature verification failed"); why != "" {
		t.Errorf("refused: %q", why)
	}
}

// The update CDN serves each channel's index and each file a release lists, by a redirect to it as
// the CDN's are, from that release; a path that is none of those finds nothing.
func TestTheUpdateCDNServesWhatTheIndexesList(t *testing.T) {
	rel := newTestRelease(t)
	dir := t.TempDir()
	versions := map[string]string{"v1": lifeVersions["v1"], "v2": lifeVersions["v2"]}
	for v, version := range versions {
		at := filepath.Join(dir, v+".release")
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}
		sums := releaseSums(version)
		if err := os.WriteFile(filepath.Join(at, "SHA256SUMS"), []byte(sums), 0o644); err != nil {
			t.Fatal(err)
		}
		rel.sign(t, filepath.Join(at, "SHA256SUMS"))
		for _, line := range strings.Split(strings.TrimSpace(sums), "\n") {
			name := strings.Fields(line)[1]
			if err := os.WriteFile(filepath.Join(at, name), []byte(v+" "+name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	cdn, err := newUpdateCDN(dir, versions, rel.key, rel.pubring)
	if err != nil {
		t.Fatal(err)
	}
	defer cdn.srv.Close()
	host := "http://127.0.0.1:" + strings.TrimPrefix(cdn.url, "http://10.0.2.2:")
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{DisableKeepAlives: true},
	}
	uki := "construct_" + versions["v2"] + ".efi"
	for _, c := range []struct {
		path, said string
		status     int
	}{
		{"/testing/SHA256SUMS", uki, http.StatusOK},
		{"/testing/" + uki, "/assets/v2/" + uki, http.StatusFound},
		{"/assets/v2/" + uki, "v2 " + uki, http.StatusOK},
		{"/assets/v1/" + uki, "", http.StatusNotFound},
		{"/assets/" + uki, "", http.StatusNotFound},
		{"/assets/v2/" + uki + "/more", "", http.StatusNotFound},
	} {
		resp, err := client.Get(host + c.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		said := string(body) + resp.Header.Get("Location")
		if resp.StatusCode != c.status || !strings.Contains(said, c.said) {
			t.Errorf("%s: %d %q, want %d with %q", c.path, resp.StatusCode, said, c.status, c.said)
		}
	}
	if n := cdn.redirects.Load(); n != 1 {
		t.Errorf("%d redirects counted, want 1", n)
	}
	if resp, err := client.Get(host + "/stable/SHA256SUMS"); err != nil {
		t.Error(err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if strings.Contains(string(body), versions["v2"]) || !strings.Contains(string(body), versions["v1"]) {
			t.Errorf("stable's index: %q", body)
		}
	}
}

// lifecycleHost puts on the fake machine's PATH what a lifecycle runs on its host: a docker that
// has the harness's QEMU image and runs the fake QEMU as its container - which starts the
// machine's swtpm itself - and a cp that gives the firmware's variable store, which the test's
// host need not have, as an empty file.
func lifecycleHost(t *testing.T, fm *fakeVM) {
	t.Helper()
	cp, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"docker": "#!/bin/sh\ncase \"$1\" in\nimage|rm) exit 0 ;;\nrun) while [ \"$1\" != construct-qemu ]; do shift; done; shift; exec qemu-system-x86_64 \"$@\" ;;\nesac\nexit 1\n",
		"cp":     "#!/bin/sh\n[ \"$1\" = /usr/share/OVMF/OVMF_VARS_4M.fd ] && exec truncate -s 0 \"$2\"\nexec " + cp + " \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(fm.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A lifecycle runs each step in turn on the machine its first stick installs, from the install to
// the reset machine's power-off, and writes what each found into its report.
func TestALifecycleRunsEveryStepIntoItsReport(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := harness.LifecycleDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, v := range lifeReleases {
		writeLifeFile(t, dir, v+".raw")
		if err := os.WriteFile(filepath.Join(dir, v+".version"), []byte(lifeVersions[v]+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	forgedSticks(t, dir)
	sg := newStickGuest(t, pullRefusals,
		[2]string{"org.gnome.Shell.Eval", "(true, 'true')\n"},
		[2]string{"install.rc", "0\n"},
		[2]string{"install.argv", installRecordsOut},
		[2]string{"/proc/uptime", "1000.00\n"},
		[2]string{"loginctl list-sessions", "session 2 " + lifecycleUser + " user yes \nsession c2 gnome-initial-setup user yes \n"},
		[2]string{"is-active", "active\n"})
	// The live session and v1 until the URL update's reboot, v2 after it.
	sg.boots = []fakeBoot{{version: lifeVersions["v1"]}, {version: lifeVersions["v1"]}, {version: lifeVersions["v2"]}}
	// The update CDN's server waits on its socket from the URL update on, which the bubble's clock
	// waits for, and no longer moves: from the forged sticks' boot, the last before it, the machine
	// answers every wait at its first ask - its sshd before its QEMU is seen to run, a restart a
	// command long - and a wait that sleeps all the same fails the test instead of hanging it.
	sg.downFor = 1
	started := sg.fm.started
	sg.fm.started = func(args []string) {
		started(args)
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasSuffix(a, "v2-unsigned.raw") }) {
			sg.fm.boots = false
		}
	}
	// Well under a run's own timeout, which would call a hang no verdict; the run takes seconds.
	watchdog := time.AfterFunc(30*time.Second, func() { panic("the lifecycle stopped: a wait after the update CDN started slept") })
	defer watchdog.Stop()
	lifecycleHost(t, sg.fm)
	sg.bubble(t, func(t *testing.T) {
		// The releases are signed on the bubble's clock, which a key made before it would postdate.
		rel := newTestRelease(t)
		for _, v := range lifeReleases {
			at := filepath.Join(dir, v+".release")
			if err := os.MkdirAll(at, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(at, "SHA256SUMS"), []byte(releaseSums(lifeVersions[v])), 0o644); err != nil {
				t.Fatal(err)
			}
			rel.sign(t, filepath.Join(at, "SHA256SUMS"))
		}
		// Its error is the checks this machine fails - the screens' looks among them - after the report.
		_ = lifecycle([]string{"-keys", filepath.Dir(rel.key)})
	})
	checks, err := harness.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"install", "the password opens the disk", "enroll a security key", "refuse a stick: uki",
		"reboot into v2", "v3 rolls back to v2", "factory reset reboots", "the reset machine powers off"} {
		if !slices.ContainsFunc(checks, func(c harness.Check) bool { return c.Name == want }) {
			t.Errorf("no %q in the report", want)
		}
	}
}
