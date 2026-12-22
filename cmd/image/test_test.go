package main

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/lock"
	"github.com/Construct-Linux/os/internal/pixels"
	"github.com/Construct-Linux/os/internal/qemu"
)

// Both units active and rated 2.0 or under; a third line, an inactive unit, a higher score or a
// missing one fails.
func TestSandboxedOK(t *testing.T) {
	for out, want := range map[string]bool{
		"cups-browsed active 1.6\ngeoclue active 1.3\n": true,
		"cups-browsed active 1.6\ngeoclue failed 1.3\n": false,
		"cups-browsed active 9.4\ngeoclue active 1.3\n": false,
		"cups-browsed active\ngeoclue active 1.3\n":     false,
		"cups-browsed active 1.6\n":                     false,
	} {
		if got := sandboxedOK(out); got != want {
			t.Errorf("%q: %v, want %v", out, got, want)
		}
	}
}

// -only runs what it names; a name no scenario answers to is said, not run as nothing.
func TestParseOnly(t *testing.T) {
	want, unknown := parseOnly("views,,panel:wifi,firefox.desktop,panel:nope,typo")
	if len(want) != 5 || !want["views"] || !want["panel:wifi"] || !want["firefox.desktop"] {
		t.Errorf("want %v", want)
	}
	if len(unknown) != 2 || unknown[0] != "panel:nope" || unknown[1] != "typo" {
		t.Errorf("unknown %v", unknown)
	}
	if !want.runs("views") || !want.runs("panel:wifi") || want.runs("idle") || want.runs("org.gnome.Maps.desktop") {
		t.Errorf("%v runs what it does not name, or not what it names", want)
	}
	all, unknown := parseOnly("")
	if len(all) != 0 || len(unknown) != 0 {
		t.Errorf("all: %v %v", all, unknown)
	}
	if !all.runs("idle") || !all.runs("org.gnome.Maps.desktop") {
		t.Error("naming nothing runs nothing")
	}
	// The scenarios a partial run leaves out unless it names them.
	if _, unknown := parseOnly("installer,system,idle"); len(unknown) != 0 {
		t.Errorf("installer, system and idle unknown: %v", unknown)
	}
}

// A session scope under root's slice that sshd registered; sshd's own unit (issue #109), the user's
// manager or another PAM service fails.
func TestSSHLoginIsSession(t *testing.T) {
	for out, want := range map[string]bool{
		"0::/user.slice/user-0.slice/session-4.scope\nsshd\n":           true,
		"0::/system.slice/sshd-vsock@3-2-1.service\n":                   false,
		"0::/user.slice/user-0.slice/user@0.service/init.scope\nsshd\n": false,
		"0::/user.slice/user-0.slice/session-4.scope\nsudo\n":           false,
	} {
		if got := sshLoginIsSession(out); got != want {
			t.Errorf("%q: %v, want %v", out, got, want)
		}
	}
}

// checkGuest is a booted machine as test's checks drive it, on a fakeVM: answer answers each
// command, a shell script as the guest runs it or, for GNOME Shell's Eval, "js:" and its
// JavaScript with the value it gives as JSON; an evalJSON's value is given as itself. Every
// command and every QMP command the machine took is in its log, at the time of the synctest bubble
// it came at, which run keeps for the fakes outside the bubble.
type checkGuest struct {
	fm     *fakeVM
	v      *qemu.VM
	g      *guest
	r      *report
	l      *lf
	answer func(cmd string) (string, int)
	keys   int
	// screens, when set, is the PNG every screenshot is: a screen drawn, which lf measures.
	screens []byte
	now     atomic.Int64
	log     []checkEvent
}

// checkEvent is a command the machine took: a script, "js:" and Eval's JavaScript, or QMP's input
// and screenshots as "key:", "point:", "button:" and "screendump:".
type checkEvent struct {
	at  time.Duration
	cmd string
}

// newCheckVM is a fakeVM whose machine answers as answer says, for a step that starts the machine
// itself.
func newCheckVM(t *testing.T, answer func(cmd string) (string, int)) *checkGuest {
	cg := &checkGuest{answer: answer}
	cg.fm = newFakeVM(t, nil)
	cg.fm.guestIn = cg.serve
	cg.fm.sent = cg.sent
	return cg
}

// newCheckGuest is a checkGuest on a machine started for it, with a report and lf for its checks.
func newCheckGuest(t *testing.T, answer func(cmd string) (string, int)) *checkGuest {
	t.Helper()
	cg := newCheckVM(t, answer)
	d, err := qemu.LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Unlock() })
	if cg.v, err = (qemu.Machine{Memory: "1G", Dir: d}).Start(); err != nil {
		t.Fatal(err)
	}
	cg.g = &guest{cid: cg.v.CID}
	cg.r = &report{dir: t.TempDir(), user: &account.Live}
	// No palette, and nothing measured unless a test says so: lf's own checks are lf_test's.
	cg.l = &lf{r: cg.r, v: cg.v, g: cg.g, menuY: map[string]int{}, k: 1, stageW: 480, stageH: 300}
	return cg
}

// run runs f in a synctest bubble, whose clock the fakes read from cg.now.
func (cg *checkGuest) run(t *testing.T, f func()) {
	synctest.Test(t, func(t *testing.T) {
		start, stop, done := time.Now(), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case <-time.After(10 * time.Millisecond):
					cg.now.Store(int64(time.Since(start)))
				}
			}
		}()
		f()
		close(stop)
		<-done
	})
}

func (cg *checkGuest) at() time.Duration { return time.Duration(cg.now.Load()) }

func (cg *checkGuest) record(cmd string) {
	cg.log = append(cg.log, checkEvent{cg.at(), cmd})
}

// serve answers a command; fakeVM holds its mu.
func (cg *checkGuest) serve(script, stdin string) (string, int) {
	if script != evalScript {
		cg.record(script)
		return cg.answer(script)
	}
	_, b64, _ := strings.Cut(stdin, "base64_decode('")
	b64, _, _ = strings.Cut(b64, "')")
	js, _ := base64.StdEncoding.DecodeString(b64)
	cmd := "js:" + string(js)
	cg.record(cmd)
	val, code := cg.answer(cmd)
	if code != 0 {
		return val, code
	}
	if strings.Contains(cmd, "JSON.stringify(x ?? null)") && val != "" {
		b, _ := json.Marshal(val)
		val = string(b)
	}
	return "(true, '" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(val) + "')\n", 0
}

// sent logs QMP's input and screenshots; fakeVM holds its mu.
func (cg *checkGuest) sent(cmd map[string]any) {
	a, _ := cmd["arguments"].(map[string]any)
	switch cmd["execute"] {
	case "send-key":
		var keys []string
		for _, k := range a["keys"].([]any) {
			keys = append(keys, k.(map[string]any)["data"].(string))
		}
		cg.record("key:" + strings.Join(keys, "+"))
		// A machine typed at without end is one whose check never ends: its power is cut, and the
		// keys after fail.
		if cg.keys++; cg.keys > 500 {
			cg.fm.powerOff()
		}
	case "input-send-event":
		var at []string
		for _, e := range a["events"].([]any) {
			d := e.(map[string]any)["data"].(map[string]any)
			if v, ok := d["value"]; ok {
				at = append(at, fmt.Sprint(v))
			} else {
				cg.record(fmt.Sprintf("button:%v", d["down"]))
			}
		}
		if at != nil {
			cg.record("point:" + strings.Join(at, ","))
		}
	case "screendump":
		file := a["filename"].(string)
		cg.record("screendump:" + strings.TrimSuffix(filepath.Base(file), ".png"))
		if cg.screens != nil && a["format"] == "png" {
			_ = os.WriteFile(file, cg.screens, 0o644)
		}
	}
}

// events are the commands logged that contain piece, in order.
func (cg *checkGuest) events(piece string) []checkEvent {
	cg.fm.mu.Lock()
	defer cg.fm.mu.Unlock()
	var es []checkEvent
	for _, e := range cg.log {
		if strings.Contains(e.cmd, piece) {
			es = append(es, e)
		}
	}
	return es
}

// first is when the first command containing piece came, and whether one did.
func (cg *checkGuest) first(piece string) (time.Duration, bool) {
	if es := cg.events(piece); len(es) > 0 {
		return es[0].at, true
	}
	return 0, false
}

// testReply is a command's answer: what it printed, and its exit status.
type testReply struct {
	out  string
	code int
}

func answered(out string) testReply   { return testReply{out, 0} }
func failedWith(out string) testReply { return testReply{out, 1} }

// systemReplies are a machine's answers to systemChecks, by a piece of the command each answers:
// good passes the check, and each of bad, in the round after the good one it is at, fails it - the
// check's first condition false and the others as good, so that each condition is seen to count.
var systemReplies = []struct {
	check, cmd string
	good       testReply
	bad        []testReply
}{
	{"audio", "wpctl status", answered(" │  * 47. Built-in Audio Analog Stereo [vol: 0.40]\n"), []testReply{failedWith(" │  * 47. Built-in Audio Analog Stereo\n")}},
	{"scx_loader runs lavd", "scxctl get", answered("running LAVD in Autopilot mode\n"), []testReply{failedWith("running LAVD in Autopilot mode\n")}},
	{"extension tilingshell@ferrarodomenico.com", "gsettings get org.gnome.shell enabled-extensions", answered("['tilingshell@ferrarodomenico.com']\n"), nil},
	{"extension tilingshell@ferrarodomenico.com", "Main.extensionManager.getUuids()", answered(`[["tilingshell@ferrarodomenico.com",1,""]]`), nil},
	{"notifications", `s.title + ": " + n.title`, answered(`[]`), nil},
	{"dns", "getent hosts dl.flathub.org", answered("151.101.1.1 dl.flathub.org\n"), []testReply{failedWith("151.101.1.1 dl.flathub.org\n")}},
	{"on demand only", "systemctl is-active docker.service containerd.service", answered("inactive\ninactive\n"), []testReply{answered("inactive\n")}},
	{"default terminal", "xdg-terminal-exec --print-id", answered("com.mitchellh.ghostty.desktop\n"), nil},
	{"the computer's default name", "hostnamectl hostname", answered("construct\nhostname-mode=none\n"), []testReply{failedWith("construct\nhostname-mode=none\n")}},
	{"mdns", `getent hosts "$(hostname).local"`, answered("192.168.1.5 construct.local\nusers:((\"avahi-daemon\n"), []testReply{failedWith("192.168.1.5 construct.local\nusers:((\"avahi-daemon\n")}},
	{"memory and network settings", "swapon --show=NAME,TYPE", answered("/dev/zram0 partition;150 0 50 268435456 fq bbr 0 always defer [defer+madvise] madvise never N \n"),
		[]testReply{answered("/dev/sda2 partition;150 0 50 268435456 fq bbr 0 always defer [defer+madvise] madvise never N \n")}},
	{"/tmp: a quarter of RAM, kept three days", "stat -f -c '%T %b %S' /tmp", answered("tmpfs\n0.25 of RAM\nq /tmp 1777 root root 3d\n"), []testReply{failedWith("tmpfs\n0.25 of RAM\nq /tmp 1777 root root 3d\n")}},
	{"ping without root", "ping -c1 -W2 127.0.0.1", answered("1 packets transmitted, 1 received, 0% packet loss\n"), []testReply{failedWith("1 packets transmitted, 1 received\n")}},
	{"the network's interface is queued by fq", "tc qdisc show dev", answered("qdisc fq 8001: root refcnt 2 limit 10000p\n"), []testReply{failedWith("qdisc fq 8001: root\n")}},
	{"the fonts' cache is the root's", "fc-match sans-serif", answered("AdwaitaSans-Regular.ttf: \"Adwaita Sans\" \"Regular\"\n"), []testReply{failedWith("AdwaitaSans-Regular.ttf: \"Adwaita Sans\" \"Regular\"\n")}},
	{"tmpfiles.d declares each path once", "grep 'Duplicate line'", answered(""), nil},
	{"tailscale", "systemctl is-active tailscaled; tailscale status", answered("active\n\"BackendState\": \"NeedsLogin\"\n"), []testReply{answered("inactive\n\"BackendState\": \"NeedsLogin\"\n")}},
	{"tailscale logs nowhere else", "grep '^TS_NO_LOGS'", answered("TS_NO_LOGS_NO_SUPPORT=true\nLogRateLimitBurst=100\n"), []testReply{failedWith("TS_NO_LOGS_NO_SUPPORT=true\nLogRateLimitBurst=100\n")}},
	{"firewall", "grep -c 'policy drop'", answered("1\nlocal=0\nnetwork=28\n"), []testReply{answered("0\nlocal=0\nnetwork=28\n")}},
	{"ssh on the network", sshOnNetworkScript, answered(sshOnNetworkGood), []testReply{failedWith(sshOnNetworkGood)}},
	{"an ssh login is a session", "cat /proc/self/cgroup", answered("0::/user.slice/user-0.slice/session-4.scope\nsshd\n"), []testReply{failedWith("0::/user.slice/user-0.slice/session-4.scope\nsshd\n")}},
	{"firewall rule", "construct firewall allow 8766/tcp", answered("allow=0\nopened=0\n1\ndeny=0\nclosed=28\nfile=1\n"), nil},
	{"firewall scan", "ip netns exec fwrule timeout 0.3", answered("1\n1\n1\n1\nunblock=0\n0\n"), nil},
	{"firewall notice opens its page", `?.policy.id ?? ""`, answered(`"io.github.construct_linux.Firewall"`), []testReply{answered(`""`)}},
	{"firewall notice silenced", "enable false; ip netns add fwmute", answered("1\n"), []testReply{answered("0\n")}},
	{"firewall notice silenced", "RemoveNotification io.github.construct_linux.Firewall scan", answered("true\n"), nil},
	{"docker", "wolfi-base echo container-ran", answered("container-ran\n"), []testReply{failedWith("container-ran\n")}},
	{"docker publishes on loopback", "docker run -d --rm -p 8766:8080", answered("8080/tcp -> 127.0.0.1:8766\n"), []testReply{failedWith("8080/tcp -> 127.0.0.1:8766\n")}},
	{"wifi supplicant", "StartServiceByName su fi.w1.wpa_supplicant1", answered("u 1\n"), []testReply{failedWith("u 1\n")}},
	{"bluetooth service", "grep -x org.bluez", answered("org.bluez\n"), []testReply{failedWith("org.bluez\n")}},
	{"vaapi", "iHD_drv_video.so", answered("  Filename                 /usr/lib/gstreamer-1.0/libgstva.so\n"), []testReply{failedWith("/usr/lib/gstreamer-1.0/libgstva.so\n")}},
	{"vscode", "code --version", answered("1.107.0\n"), []testReply{failedWith("1.107.0\n")}},
	{"printing", "lpstat -r", answered("scheduler is running\n"), []testReply{failedWith("scheduler is running\n")}},
	{"updates services", "grep -xE 'org.freedesktop.fwupd|org.freedesktop.sysupdate1'", answered("org.freedesktop.fwupd org.freedesktop.sysupdate1 "), []testReply{failedWith("org.freedesktop.fwupd org.freedesktop.sysupdate1 ")}},
	{"only the followed channel updates without a password", "pkcheck --action-id org.freedesktop.sysupdate1.update", answered("host/host=0\ncomponent/stable=2\ncomponent/testing=2\n"),
		[]testReply{failedWith("host/host=0\ncomponent/stable=2\ncomponent/testing=2\n")}},
	{"laptop services", "grep -l iio-sensor-proxy.service", answered("/usr/lib/udev/rules.d/80-iio-sensor-proxy.rules\n"), []testReply{failedWith("/usr/lib/udev/rules.d/80-iio-sensor-proxy.rules\n")}},
	{"network-facing services sandboxed", "systemctl start geoclue.service", answered("cups-browsed active 1.6\ngeoclue active 1.3\n"), []testReply{failedWith("cups-browsed active 1.6\ngeoclue active 1.3\n")}},
	{"KVM for the session", "stat -c %a /dev/kvm", answered("666\n"), nil},
	{"fingerprint beside the password", "net.reactivated.Fprint", answered("net.reactivated.Fprint\n/etc/pam.d/gdm-fingerprint \n"), []testReply{failedWith("net.reactivated.Fprint\n/etc/pam.d/gdm-fingerprint \n")}},
	{"setuid programs", "find / -xdev -type f -perm /6000", answered(setuidOnRoot() + " \nenabled\n"), []testReply{failedWith(setuidOnRoot() + " \nenabled\n")}},
	{"wolfi container", "distrobox create --yes", answered("apk-tools 3.0.3\naws-cli/2.31.0 Python/3.13.7\nGoogle Cloud SDK 545.0.0\nghostty-terminfo\n"),
		[]testReply{failedWith("apk-tools 3.0.3\naws-cli/2.31.0\nGoogle Cloud SDK 545.0.0\nghostty-terminfo\n")}},
	{"ghostty's terminfo", "TERM=xterm-ghostty tput colors", answered("256\n1\n"), []testReply{failedWith("256\n1\n")}},
	{"command-line tools", "task --version", answered("3.55.0\nlo: flags=73<UP,LOOPBACK,RUNNING>  mtu 65536\npigz 2.8\n"), []testReply{failedWith("3.55.0\nlo: flags=73<UP,LOOPBACK,RUNNING>\n")}},
	{"manuals", "man -w top", answered("/usr/share/man/man1/top.1.gz\nls (1)               - list directory contents\n"), []testReply{failedWith("/usr/share/man/man1/top.1.gz\nls (1)\n")}},
	{"~/.local/bin last on the PATH", "systemctl --user show-environment | grep '^PATH='",
		answered("PATH=/usr/local/bin:/usr/bin:/var/home/live/.local/bin\nPATH=/usr/local/bin:/bin:/usr/bin:/var/home/live/.local/bin\n"),
		[]testReply{failedWith("PATH=/usr/bin:/var/home/live/.local/bin\nPATH=/bin:/var/home/live/.local/bin\n")}},
	{"a login shell reads ~/.bashrc", "CONSTRUCT_RC=read", answered("rc=read\n"), []testReply{failedWith("rc=read\n")}},
	{"flathub", "flatpak install --system --noninteractive -y flathub com.google.Chrome", answered("Ref: app/com.google.Chrome/x86_64/stable\n"), []testReply{failedWith("Ref: app/com.google.Chrome/x86_64/stable\n")}},
	{"gtk4 theme in flatpak", `grep -c "prefers-color-scheme"`, answered("2\n"), []testReply{failedWith("2\n")}},
	{"gtk3 theme in flatpak", "gtk-3.0/gtk.css", answered("Orchis-Construct-Dark\n"), []testReply{failedWith("Orchis-Construct-Dark\n")}},
	{"the brand's wallpaper", "for k in picture-uri picture-uri-dark", answered("/usr/share/backgrounds/construct/light.png\n/usr/share/backgrounds/construct/dark.png\n"),
		[]testReply{failedWith("/usr/share/backgrounds/construct/light.png\n/usr/share/backgrounds/construct/dark.png\n")}},
}

// sshOnNetworkGood is what sshOnNetworkScript writes on a machine whose firewall and sshd are right.
const sshOnNetworkGood = "enabled=disabled\nrdp=1\nbefore=7\nlogged=0\nbroadcast=1\nstart=0\nSSH-2.0-OpenSSH_10.2\n" +
	"keys=/etc/ssh/ssh_host_ed25519_key /etc/ssh/ssh_host_mldsa44_ed25519_key\n" +
	"kexalgorithms mlkem768x25519-sha256,sntrup761x25519-sha512\nhostkeyalgorithms ssh-mldsa44-ed25519,ssh-ed25519\n" +
	"passwordauthentication no\nkbdinteractiveauthentication no\npermitemptypasswords no\nusepam yes\n" +
	"kex: algorithm: mlkem768x25519-sha256\nServer host key: ssh-mldsa44-ed25519\nclassical=0\n"

// systemMachine answers systemChecks in round: 0 is a machine that passes every check, and each
// round after it gives the checks that have one their bad reply at it. What the checks wait for
// comes late, at the second time it is asked, so that waiting is seen to count: the scheduler, the
// firewall's notice and the Construct app's window it opens, and the line ~/.bashrc writes once
// Ghostty runs it. In round 1 the scheduler never comes up; in round 2 the notice opens no window.
func systemMachine(round int) func(string) (string, int) {
	var sched, told, windows, polls int
	var notified, opened, ghostty bool
	return func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "cat /sys/kernel/sched_ext/state"):
			if sched++; sched < 2 || round == 1 {
				return "disabled\n", 0
			}
			return "enabled\nlavd\n", 0
		case strings.Contains(cmd, "getSources().flatMap(s => s.notifications.map(n => n.title));"):
			if told++; told == 2 {
				notified = true
			}
			if notified {
				return `["Someone is scanning this computer"]`, 0
			}
			return `[]`, 0
		case strings.Contains(cmd, "forEach(s => s.destroy())"):
			notified = false
			return "", 0
		case strings.Contains(cmd, `?.activate(); true`):
			opened = round != 2
			return "true", 0
		case strings.Contains(cmd, `lookup_app("io.github.construct_linux.Construct.desktop")?.get_windows()`):
			if windows++; opened && windows > 1 {
				return "1", 0
			}
			return "0", 0
		case strings.Contains(cmd, `lookup_app("io.github.construct_linux.Construct.desktop")?.request_quit()`):
			opened = false
			return "true", 0
		case strings.Contains(cmd, `lookup_app("com.mitchellh.ghostty.desktop").open_new_window(-1)`):
			ghostty = true
			return "true", 0
		case strings.Contains(cmd, "cat /tmp/bashrc-read 2>/dev/null"):
			if ghostty {
				polls++
			}
			if polls < 2 {
				return "", 0
			}
			return "bash himBHs\n", 0
		case strings.Contains(cmd, "cat /tmp/bashrc-read; rm -f /tmp/bashrc-once"):
			if polls < 2 {
				return "", 0
			}
			if round == 1 {
				return "bash himBHs\n", 1
			}
			return "bash himBHs\n", 0
		}
		for _, x := range systemReplies {
			if strings.Contains(cmd, x.cmd) {
				a := x.good
				if round > 0 && round <= len(x.bad) {
					a = x.bad[round-1]
				}
				return a.out, a.code
			}
		}
		return "", 0
	}
}

// A machine that answers as a good one passes every system check, and each check fails on the
// answer that should fail it, the others still good; what a check waits for is waited for.
func TestSystemChecks(t *testing.T) {
	// The lock the command-line tools' task is checked against.
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("image", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (lock.File{Ours: []lock.Pin{{Name: "task", Version: "3.55.0-r0", Origin: "task"}}}).Write(lock.Roots["rootfs.tar"]); err != nil {
		t.Fatal(err)
	}
	for round := range 3 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			cg := newCheckGuest(t, systemMachine(round))
			cg.run(t, func() { cg.r.systemChecks(cg.g) })
			results := map[string]result{}
			for _, x := range cg.r.results {
				results[x.name] = x
			}
			want := map[string]bool{}
			for _, x := range systemReplies {
				if round == 0 {
					want[x.check] = true
				} else if round <= len(x.bad) {
					want[x.check] = false
				}
			}
			switch round {
			case 0:
				for _, x := range cg.r.results {
					want[x.name] = true
				}
				want["sched_ext"], want["firewall scan notice"], want["ghostty's shell reads ~/.bashrc"] = true, true, true
				// Asked every 2 s: up at the second answer.
				if took := results["sched_ext"].took; took < 2*time.Second {
					t.Errorf("sched_ext waited %v for the loader, which answered at its second ask, 2 s apart", took)
				}
				// Taken as soon as it is there, not at the end of its wait.
				if took := results["firewall scan notice"].took; took >= 10*time.Second {
					t.Errorf("the notice, there at the second ask, was waited for %v", took)
				}
			case 1:
				want["sched_ext"], want["ghostty's shell reads ~/.bashrc"] = false, false
			case 2:
				want["firewall notice opens its page"] = false
			}
			for name, pass := range want {
				x, found := results[name]
				if !found || x.skipped || x.ok != pass {
					t.Errorf("%s: found %v, skipped %v, passed %v, want passed %v: %s", name, found, x.skipped, x.ok, pass, x.detail)
				}
			}
		})
	}
}

// testLookupApp is the app id a shell command names.
var testLookupApp = regexp.MustCompile(`lookup_app\("([^"]+)"\)`)

// appWindows is GNOME Shell's apps as the checks that open them see them, by id: an app activated
// - or Settings, started on a panel - has mapped its window by the second time its windows are
// counted, and closes it when asked to quit. Its value is how many times they were counted since
// it started.
type appWindows map[string]int

// answer answers cmd when it is about an app's windows.
func (w appWindows) answer(cmd string) (string, bool) {
	id := ""
	if m := testLookupApp.FindStringSubmatch(cmd); m != nil {
		id = m[1]
	}
	switch {
	case strings.Contains(cmd, `(a.activate(), "launched")`):
		w[id] = 0
		return `"launched"`, true
	case strings.Contains(cmd, "gnome-control-center "):
		w[settingsApp] = 0
		return "", true
	case strings.Contains(cmd, "?.get_windows().length ?? 0"):
		n, running := w[id]
		if !running {
			return "0", true
		}
		w[id]++
		return fmt.Sprint(min(n, 1)), true
	case strings.Contains(cmd, `)?.get_title() ?? ""`):
		return `"` + strings.TrimSuffix(id, ".desktop") + `"`, true
	case strings.Contains(cmd, "?.request_quit(); true"):
		delete(w, id)
		return "true", true
	}
	return "", false
}

// Each app and panel the run names opens, is shot a few seconds in, and is quit, with the dialogs
// it left waited for until gone; Software is shot on its Installed page. Nothing else is opened.
func TestAppsAndPanels(t *testing.T) {
	const calc, software = "org.gnome.Calculator.desktop", "org.gnome.Software.desktop"
	w, dialogs := appWindows{}, 0
	cg := newCheckGuest(t, func(cmd string) (string, int) {
		if a, ok := w.answer(cmd); ok {
			return a, 0
		}
		switch {
		case strings.Contains(cmd, "modalDialogGroup.get_children().forEach(d => d.close?.())"):
			dialogs = 1
			return "true", 0
		// A dialog takes a moment to close.
		case strings.Contains(cmd, "modalDialogGroup.get_n_children() === 0"):
			if dialogs > 0 {
				dialogs--
				return "false", 0
			}
			return "true", 0
		}
		return "", 0
	})
	cg.run(t, func() { cg.r.appsAndPanels(cg.g, cg.l, wanted{calc: true, software: true, "panel:wifi": true}) })
	for _, name := range []string{calc, calc + " quit", software, software + " quit", "panel:wifi"} {
		if x, found := checkOf(cg.r, name); !found || !x.ok {
			t.Errorf("%s: found %v, passed %v: %s", name, found, x.ok, x.detail)
		}
	}
	for _, e := range cg.events(`(a.activate(), "launched")`) {
		if id := testLookupApp.FindStringSubmatch(e.cmd)[1]; id != calc && id != software {
			t.Errorf("%s opened, which the run does not name", id)
		}
	}
	launched, _ := cg.first(`lookup_app("` + software + `"); a ?`)
	if installed := cg.events("gnome-software --mode=installed"); len(installed) != 1 || installed[0].at < launched {
		t.Errorf("Software's Installed page asked %d times, want once once it opened", len(installed))
	}
	for _, id := range []string{calc, software} {
		title, _ := cg.first(`lfAppWindow("` + id + `")?.get_title()`)
		shot, found := cg.first("screendump:" + strings.TrimSuffix(id, ".desktop"))
		if !found || shot-title < 5*time.Second {
			t.Errorf("%s shot %v after its window was there, want a few seconds in", id, shot-title)
		}
	}
	// Each quit's dialogs asked after until none is left, before the next app starts.
	var asks []int
	for _, e := range cg.log {
		switch {
		case strings.Contains(e.cmd, "?.request_quit(); true"):
			asks = append(asks, 0)
		case strings.Contains(e.cmd, "get_n_children() === 0") && len(asks) > 0:
			asks[len(asks)-1]++
		}
	}
	if len(asks) < 2 || asks[0] < 2 || asks[1] < 2 {
		t.Errorf("the dialogs each app left were asked after %v times, want until they had gone", asks)
	}
}

// TestDeadKeys types accents on latam into the overview's search of a shell that composes them
// once its keymap has the layout, a few seconds after the source is set, and only in the search
// entry it focused once the overview had shown; one whose IBus composes nothing fails.
func TestDeadKeys(t *testing.T) {
	for _, composes := range []bool{true, false} {
		t.Run(fmt.Sprint(composes), func(t *testing.T) {
			var cg *checkGuest
			latam, shown, hidden := time.Duration(-1), 0, 0
			focused, collectedHidden := false, true
			cg = newCheckGuest(t, func(cmd string) (string, int) {
				switch {
				case strings.Contains(cmd, "pgrep -u live -x gnome-shell"):
					return "1234\n", 0
				case strings.Contains(cmd, "gsettings get org.gnome.desktop.input-sources sources"):
					return "[('xkb', 'us')]\n", 0
				case strings.Contains(cmd, `sources "[('xkb', 'latam')]"`):
					latam = cg.at()
				case strings.Contains(cmd, "Main.overview.show(); true"):
					shown = 0
				case strings.HasSuffix(cmd, overviewHidden):
					hidden++
					return fmt.Sprint(hidden > 1), 0
				case strings.HasSuffix(cmd, overviewShown):
					shown++
					return fmt.Sprint(shown > 1), 0
				case strings.Contains(cmd, "set_key_focus(Main.overview.searchEntry)"):
					focused = shown > 1
				case strings.Contains(cmd, "Main.overview.hide(); true"):
					hidden = 0
				case strings.Contains(cmd, "imports.system.gc()"):
					collectedHidden = collectedHidden && hidden > 1
				case strings.Contains(cmd, "Main.overview.searchEntry.get_text() === "):
					text := ""
					for i, e := range cg.log {
						if e.cmd == "key:bracket_left" && i+1 < len(cg.log) && cg.log[i+1].cmd == "key:a" {
							if focused && composes && latam >= 0 && e.at-latam >= 2500*time.Millisecond {
								text += "á"
							} else {
								text += "[a"
							}
						}
					}
					return fmt.Sprint(text == strings.Repeat("á", 20)), 0
				}
				return "", 0
			})
			cg.run(t, func() { cg.r.deadKeys(cg.v, cg.g) })
			x, _ := checkOf(cg.r, "dead keys")
			if x.ok != composes {
				t.Errorf("dead keys passed %v on a shell that composes %v: %s", x.ok, composes, x.detail)
			}
			if !collectedHidden {
				t.Error("the session collected its garbage before the overview had hidden")
			}
		})
	}
}

// suspendMachine is a machine as suspend sees it: it stops answering a second after it is asked
// to suspend, is asleep two seconds later - a key before that wakes nothing - and, woken by a
// key, answers again 20 s on, its suspends counted one more; its sleep hook's line and its network
// come at their second ask. One that sleeps never stays awake when asked to suspend; its first
// uptime is one it cannot read.
func suspendMachine(cg **checkGuest, sleeps bool) func(string) (string, int) {
	suspended, woke := time.Duration(-1), time.Duration(-1)
	var hooks, nets, uptimes int
	return func(cmd string) (string, int) {
		now := (*cg).at()
		if suspended >= 0 && woke < 0 {
			for _, e := range (*cg).log {
				if e.cmd == "key:shift" && e.at >= suspended+3*time.Second {
					woke = e.at
					break
				}
			}
		}
		if suspended >= 0 && now >= suspended+time.Second && (woke < 0 || now < woke+20*time.Second) {
			return connectionRefused, 255
		}
		switch {
		case strings.Contains(cmd, "cat /sys/power/suspend_stats/success"):
			if woke >= 0 {
				return "4\n", 0
			}
			return "3\n", 0
		case strings.Contains(cmd, "/proc/uptime"):
			if uptimes++; uptimes == 1 && !sleeps {
				return "", 1
			}
			return fmt.Sprintf("%.2f\n", 100+now.Seconds()), 0
		case strings.Contains(cmd, "systemctl suspend --no-block"):
			if sleeps {
				suspended = now
			}
		case strings.Contains(cmd, "Main.screenShield.locked"):
			return "true", 0
		case strings.Contains(cmd, "MESSAGE_ID=8b1d2f6c3a4e4d0f9c7b5a2e1f6d3c4b"):
			if hooks++; hooks > 1 {
				return "Slept 1m2s, used 0.4% of the battery\n", 0
			}
		case strings.Contains(cmd, "nmcli -t -f STATE general"):
			if nets++; nets > 1 {
				return "connected\n", 0
			}
			return "connecting\n", 0
		}
		return "", 0
	}
}

// A machine that sleeps and wakes passes, its sleep's window from the uptime before to the uptime
// after; one that never sleeps fails, and a window it could not read both ends of is none.
func TestSuspend(t *testing.T) {
	for _, sleeps := range []bool{true, false} {
		t.Run(fmt.Sprint(sleeps), func(t *testing.T) {
			var cg *checkGuest
			cg = newCheckGuest(t, suspendMachine(&cg, sleeps))
			var took time.Duration
			cg.run(t, func() {
				start := time.Now()
				cg.r.suspend(cg.v, cg.g)
				took = time.Since(start)
			})
			want := map[string]bool{"suspend and resume": sleeps}
			if sleeps {
				want["locked after resume"], want["the suspend is measured"], want["network after resume"] = true, true, true
				if x, _ := checkOf(cg.r, "suspend and resume"); x.detail != "suspends: 3 -> 4" {
					t.Errorf("suspend and resume: %s, want the count before and after", x.detail)
				}
				if w := cg.r.sleepWindow; w[0] < 100 || w[1]-w[0] < 20 {
					t.Errorf("the sleep's window %v is not from the uptime before it to the uptime after", w)
				}
				// Slept once: the machine is not put to sleep, or waited for, again.
				if took > time.Minute {
					t.Errorf("the suspend took %v", took)
				}
			} else if cg.r.sleepWindow != [2]float64{} {
				t.Errorf("a window %v without its start", cg.r.sleepWindow)
			}
			for name, pass := range want {
				if x, found := checkOf(cg.r, name); !found || x.ok != pass {
					t.Errorf("%s: found %v, passed %v, want %v: %s", name, found, x.ok, pass, x.detail)
				}
			}
			if !sleeps && len(cg.r.results) != 1 {
				t.Errorf("a machine that never slept was checked for its resume: %v", cg.r.results)
			}
		})
	}
}

// A stick's live session offers the installer a few seconds after login, its pages walk, and its
// window is centred, shot once drawn there and closed until gone; anywhere else it is not offered.
// A stick on which it never opens fails, and nothing is shot.
func TestInstaller(t *testing.T) {
	for _, c := range []struct {
		name         string
		stick, opens bool
	}{{"stick", true, true}, {"disk", false, false}, {"stick without it", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			asks, deleted := 0, -1
			cg := newCheckGuest(t, func(cmd string) (string, int) {
				switch {
				case strings.Contains(cmd, "return "+installerWindows+".length;"):
					asks++
					if deleted >= 0 {
						deleted++
					}
					return fmt.Sprint(map[bool]int{true: 1}[c.opens && asks >= 3 && deleted < 2]), 0
				case strings.Contains(cmd, "w.delete(global.get_current_time())"):
					deleted = 0
				case strings.Contains(cmd, "walk-installer.py"):
					if c.stick && !c.opens {
						return "walked\n", 1
					}
					return "walked\n", 0
				}
				return "", 0
			})
			cg.run(t, func() { cg.r.installer(cg.v, cg.g, cg.l, c.stick) })
			for name, pass := range map[string]bool{"installer offered": c.opens == c.stick, "installer's pages": c.opens || !c.stick} {
				if x, found := checkOf(cg.r, name); !found || x.ok != pass {
					t.Errorf("%s: found %v, passed %v, want %v: %s", name, found, x.ok, pass, x.detail)
				}
			}
			counted := cg.events("return " + installerWindows + ".length;")
			shot, found := cg.first("screendump:installer")
			if !c.opens {
				if found {
					t.Error("an installer that never opened was shot")
				}
				return
			}
			// Asked every 2 s, it opened at the third.
			if counted[2].at-counted[0].at < 4*time.Second {
				t.Errorf("the installer was counted at %v, %v and %v", counted[0].at, counted[1].at, counted[2].at)
			}
			moved, _ := cg.first("w.move_frame(")
			if !found || shot-moved < 2*time.Second {
				t.Errorf("the installer was shot %v after it was moved: found %v", shot-moved, found)
			}
			// Gone at the second count after its close, a quarter second apart.
			if n := len(counted); n != 5 || counted[4].at-counted[3].at < 200*time.Millisecond {
				t.Errorf("the closed installer was counted %d times, %v", n-3, counted[3:])
			}
		})
	}
}

// Each shell view opens, is given its settle - and its wake: the search's results, the lock
// screen's display - before it is shot, and closes; the lock screen alone is checked for what it
// shows of the extensions.
func TestShellViews(t *testing.T) {
	searching := 0
	cg := newCheckGuest(t, func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, `searchEntry.set_text("se")`):
			searching = 2
		// The providers take a moment to answer.
		case strings.Contains(cmd, "searchInProgress === false"):
			if searching > 0 {
				searching--
			}
			return fmt.Sprint(searching == 0), 0
		case strings.Contains(cmd, `lookup("tilingshell@ferrarodomenico.com")?.state`):
			return `"1"`, 0
		case strings.Contains(cmd, "Object.entries(Main.panel.statusArea)"):
			return `[]`, 0
		}
		return "true", 0
	})
	cg.run(t, func() { cg.r.shellViews(cg.v, cg.g, cg.l) })
	for _, s := range shellViews {
		if x, found := checkOf(cg.r, "view:"+s.name); !found || !x.ok {
			t.Errorf("view:%s: found %v, passed %v: %s", s.name, found, x.ok, x.detail)
		}
	}
	var opened time.Duration
	for i, e := range cg.log {
		name, isShot := strings.CutPrefix(e.cmd, "screendump:shell-")
		if !isShot {
			if strings.HasPrefix(e.cmd, "js:") && strings.Contains(e.cmd, lfPrelude) && !strings.Contains(e.cmd, "async") {
				opened = e.at
			}
			continue
		}
		s := shellViews[slices.IndexFunc(shellViews, func(s shellView) bool { return s.name == name })]
		settle := cmp.Or(s.settle, shellSettle)
		if e.at-opened < settle {
			t.Errorf("%s shot %v after it was opened, want its settle, %v", name, e.at-opened, settle)
		}
		if s.close != "" && !slices.ContainsFunc(cg.log[i:], func(c checkEvent) bool { return strings.HasSuffix(c.cmd, s.close+"; true") }) {
			t.Errorf("%s was not closed after its shot", name)
		}
		if name == "overview-search" && searching != 0 {
			t.Error("the search was shot before its results came")
		}
	}
	for _, name := range []string{"locked: tilingshell stays enabled", "locked: no extension in the panel"} {
		var found int
		for _, x := range cg.r.results {
			if x.name == name {
				found++
			}
		}
		if found != 1 {
			t.Errorf("%s checked %d times, want at the lock screen", name, found)
		}
	}
}

// drawnScreen is a screen of checkGuest's 480x300 stage with something drawn on it: two halves of
// two colours.
func drawnScreen(t *testing.T) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 480, 300))
	for y := range 300 {
		for x := range 480 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(17 + x/240*20), G: 24, B: 30, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// textEditor is Text Editor as gtkViews drives it, its window at editorFrame: a popover opens
// 1.5 s after F10 until Escape, and a tooltip 2.5 s after the pointer rests on the New Tab button;
// killed, its process is gone half a second later and its window a second later; asked to quit
// with something typed, it asks first and keeps its window. A plain one opens no popover or
// tooltip and quits without asking.
type textEditor struct {
	cg                *checkGuest
	plain             bool
	running           bool
	counts, killAsks  int
	started, killed   time.Duration
	quitAsked, closed bool
}

var editorFrame = pixels.Rect{X: 100, Y: 50, W: 300, H: 200}

func (te *textEditor) answer(cmd string) (string, int) {
	cg, now := te.cg, te.cg.at()
	gone := te.killed >= 0 && (now >= te.killed+time.Second || te.killAsks > 100)
	if gone {
		te.running = false
	}
	switch {
	case strings.Contains(cmd, `(a.activate(), "launched")`):
		*te = textEditor{cg: cg, plain: te.plain, running: true, started: now, killed: -1}
		return `"launched"`, 0
	case strings.Contains(cmd, "?.get_windows().length ?? 0"):
		if !te.running {
			return "0", 0
		}
		te.counts++
		return fmt.Sprint(min(te.counts-1, 1)), 0
	case strings.Contains(cmd, `)?.get_title() ?? ""`):
		return `"Untitled Document 1"`, 0
	case strings.Contains(cmd, "return lfWindow(w);"):
		return fmt.Sprintf(`{"X":%d,"Y":%d,"W":%d,"H":%d}`, editorFrame.X, editorFrame.Y, editorFrame.W, editorFrame.H), 0
	case strings.Contains(cmd, "global.get_window_actors().length"):
		return fmt.Sprint(4 + te.popover(now) + te.tooltip(now)), 0
	case strings.Contains(cmd, `").maximize(); return true;`), strings.Contains(cmd, "launch_uris("):
		return "true", 0
	case strings.Contains(cmd, ".get_pids()"):
		if te.running && te.killed < 0 {
			return `"4321"`, 0
		}
		return `""`, 0
	case strings.HasPrefix(cmd, "kill -0 4321"):
		if te.killAsks++; now >= te.killed+500*time.Millisecond || te.killAsks > 100 {
			return "", 1
		}
	case strings.HasPrefix(cmd, "kill 4321"):
		te.killed, te.killAsks = now, 0
	case strings.Contains(cmd, ".request_quit(); true"):
		te.quitAsked = true
		typed := slices.ContainsFunc(cg.log, func(e checkEvent) bool { return e.cmd == "key:ret" && e.at >= te.started })
		te.closed = te.plain || !typed
	case strings.Contains(cmd, ".get_n_windows()"):
		return map[bool]string{true: "1", false: "0"}[te.running && !te.closed], 0
	}
	return "", 0
}

// popover is 1 while F10's popover is open.
func (te *textEditor) popover(now time.Duration) int {
	open := false
	for _, e := range te.cg.log {
		switch e.cmd {
		case "key:f10":
			open = !te.plain && now >= e.at+1500*time.Millisecond
		case "key:esc":
			open = false
		}
	}
	return map[bool]int{true: 1}[open]
}

// tooltip is 1 while the New Tab button's tooltip shows: the pointer on it, at rest for long
// enough.
func (te *textEditor) tooltip(now time.Duration) int {
	x, y := absPoint(editorFrame.X+105, editorFrame.Y+23, 480, 300)
	on := fmt.Sprintf("point:%d,%d", x, y)
	var last checkEvent
	for _, e := range te.cg.log {
		if strings.HasPrefix(e.cmd, "point:") {
			last = e
		}
	}
	return map[bool]int{true: 1}[!te.plain && last.cmd == on && now >= last.at+2500*time.Millisecond]
}

// Text Editor's views - its popover, its maximize button under the pointer and held, its tooltip,
// a dialog and its focus, maximized, a banner and a destructive confirmation - each open as asked
// and are shot once drawn, in both schemes; the light ones by light's rules, and lf measures the
// focus in both and the light window in light. An editor that opens no popover or tooltip, or
// quits without asking, fails those.
func TestGTKViews(t *testing.T) {
	for _, c := range []struct {
		name         string
		light, plain bool
	}{{"dark", false, false}, {"light", true, false}, {"plain", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			te := &textEditor{plain: c.plain, killed: -1}
			cg := newCheckGuest(t, func(cmd string) (string, int) { return te.answer(cmd) })
			te.cg, cg.screens, cg.l.ok = cg, drawnScreen(t), true
			var returned time.Duration
			cg.run(t, func() {
				start := time.Now()
				cg.r.gtkViews(cg.v, cg.g, cg.l, c.light)
				returned = time.Since(start)
			})
			suffix := map[bool]string{true: "-light"}[c.light]
			for _, v := range []string{"popover", "hover", "pressed", "tooltip", "dialog", "focus", "maximized", "banner", "destructive"} {
				want := !c.plain || v != "popover" && v != "tooltip" && v != "destructive"
				if x, found := checkOf(cg.r, "view:gtk-"+v+suffix); !found || x.ok != want {
					t.Errorf("view:gtk-%s%s: found %v, passed %v, want %v: %s", v, suffix, found, x.ok, want, x.detail)
				}
				// lf measures the focus, and the light window in light where gtkLight knows it.
				_, focus := checkOf(cg.r, "lf: focus gtk-"+v+suffix)
				_, window := checkOf(cg.r, "lf: window gtk-"+v+suffix)
				if focus != (v == "focus") || window != (c.light && slices.Contains(gtkLightMeasured, "gtk-"+v) || v == "maximized") {
					t.Errorf("gtk-%s%s: lf measured its focus %v, its window %v", v, suffix, focus, window)
				}
			}
			if c.plain {
				return
			}
			at := func(piece string) time.Duration {
				d, found := cg.first(piece)
				if !found {
					t.Errorf("never: %s", piece)
				}
				return d
			}
			after := func(what string, early, late time.Duration, least time.Duration) {
				if late-early < least {
					t.Errorf("%s %v after, want %v", what, late-early, least)
				}
			}
			launch := cg.events(`(a.activate(), "launched")`)
			titles := cg.events(`)?.get_title() ?? ""`)
			if len(launch) != 2 || len(titles) != 2 {
				t.Fatalf("Text Editor opened %d times, its window seen %d", len(launch), len(titles))
			}
			if c.light {
				after("Text Editor opened in the light scheme", at("color-scheme default"), launch[0].at, 2*time.Second)
				after("the views returned from the dark scheme", at("color-scheme prefer-dark"), returned, 2*time.Second)
				for name, s5 := range map[string]bool{"gtk-popover-light": true, "gtk-maximized-light": false} {
					var spec struct{ Rules []string }
					b, _ := os.ReadFile(filepath.Join(cg.r.dir, name+".json"))
					if err := json.Unmarshal(b, &spec); err != nil || !slices.Contains(spec.Rules, "C2") || slices.Contains(spec.Rules, "S5") != s5 {
						t.Errorf("%s's rules %v, want light's: C2, and S5 but maximized: %v", name, spec.Rules, err)
					}
				}
			}
			after("the window was read", titles[0].at, at("return lfWindow(w);"), 3*time.Second)
			// The maximize button, then the New Tab button, each reached in two moves.
			button := func(x, y int) [2]string {
				ax, ay := absPoint(x-6, y, 480, 300)
				bx, by := absPoint(x, y, 480, 300)
				return [2]string{fmt.Sprintf("point:%d,%d", ax, ay), fmt.Sprintf("point:%d,%d", bx, by)}
			}
			for _, b := range [][2]string{button(editorFrame.X+editorFrame.W-61, editorFrame.Y+23), button(editorFrame.X+105, editorFrame.Y+23)} {
				i := slices.IndexFunc(cg.log, func(e checkEvent) bool { return e.cmd == b[0] })
				if i < 0 || i+1 >= len(cg.log) || cg.log[i+1].cmd != b[1] {
					t.Errorf("the pointer never went %s then %s", b[0], b[1])
					continue
				}
				after("the pointer's second move", cg.log[i].at, cg.log[i+1].at, 300*time.Millisecond)
			}
			after("the dialog shot", at("key:ctrl+comma"), at("screendump:gtk-dialog"), 2*time.Second)
			after("the maximized window shot", at(`").maximize(); return true;`), at("screendump:gtk-maximized"), 2*time.Second)
			after("the file changed", at("launch_uris("), at(`printf "two\n"`), 4*time.Second)
			after("the banner shot", at(`printf "two\n"`), at("screendump:gtk-banner"), 3*time.Second)
			// Each stop waits for the editor's window to have gone, and no longer.
			kills, cleared := cg.events("kill 4321"), cg.events("rm -rf /var/home/live/.local/share/org.gnome.TextEditor")
			if len(kills) != 2 || len(cleared) != 2 {
				t.Fatalf("Text Editor killed %d times, cleared %d", len(kills), len(cleared))
			}
			for i := range kills {
				if d := cleared[i].at - kills[i].at; d < time.Second || d > 1500*time.Millisecond {
					t.Errorf("stop %d waited %v for a window gone a second after the kill", i, d)
				}
			}
			if n := len(cg.events("kill -0 4321")); n > 10 {
				t.Errorf("the killed editor was asked after %d times", n)
			}
			typed := slices.IndexFunc(cg.log, func(e checkEvent) bool { return e.cmd == "key:ret" && e.at > titles[1].at })
			if typed < 0 {
				t.Fatal("nothing typed into the second editor")
			}
			first := slices.IndexFunc(cg.log[:typed], func(e checkEvent) bool { return strings.HasPrefix(e.cmd, "key:") && e.at > titles[1].at })
			after("the second editor typed into", titles[1].at, cg.log[first].at, 3*time.Second)
			after("its windows counted", at(`lookup_app("org.gnome.TextEditor.desktop").request_quit(); true`), at(".get_n_windows()"), 2*time.Second)
		})
	}
}

// A run boots the ext4 disk, unfilmed, waits for its sshd and then its shell, takes what -only
// names with the views' clock and readings held, and writes its report; a disk that never answers
// fails, said so.
func TestTestBootsAndRunsWhatItNames(t *testing.T) {
	for _, answers := range []bool{true, false} {
		t.Run(fmt.Sprint(answers), func(t *testing.T) {
			t.Chdir(t.TempDir())
			sshd, shell, system := 0, 0, systemMachine(0)
			cg := newCheckVM(t, func(cmd string) (string, int) {
				switch {
				// Booting: its sshd and its shell answer at the second ask.
				case cmd == "true":
					if sshd++; !answers || sshd < 2 {
						return connectionRefused, 255
					}
				case strings.Contains(cmd, "Main.layoutManager._startingUp === false"):
					shell++
					return fmt.Sprint(shell > 1), 0
				case strings.Contains(cmd, "secret-tool lookup harness probe"):
					return "kept\n", 0
				case strings.Contains(cmd, "Main.panel.statusArea.vitalsMenu"):
					return "3", 0
				case strings.Contains(cmd, "?.get_windows().length ?? 0"):
					return "0", 0
				case strings.Contains(cmd, "/USBTEST$/"):
					return "/run/media/live/USBTEST\n", 0
				}
				return system(cmd)
			})
			cg.fm.boots = true
			var err error
			cg.run(t, func() { err = test([]string{"-only", "system"}) })
			report, rerr := os.ReadFile(filepath.Join(harness.TestDir, "report.txt"))
			if !answers {
				if err == nil || !strings.Contains(err.Error(), "never answered") || rerr == nil {
					t.Errorf("a disk that never answered: %v, its report %q", err, report)
				}
				return
			}
			if err == nil || err.Error() == "GNOME Shell never answered Eval" || rerr != nil {
				t.Fatalf("the run ended %v, its report %v", err, rerr)
			}
			lines := strings.Split(string(report), "\n")
			for _, want := range []string{"PASS boot: ", "PASS shell: ", "SKIP boot film: ", "PASS the login keyring is open: "} {
				if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, want) }) {
					t.Errorf("no %q in the report", want)
				}
			}
			for _, not := range []string{": views' clock:", ": views' readings:", ": construct bench:", ": dead keys:"} {
				if strings.Contains(string(report), not) {
					t.Errorf("%q in the report of a run of the system's checks", not)
				}
			}
		})
	}
}

// desktopGuest is a session as desktopViews drives it: Settings open from the step before, its
// window gone 25 s after it is first asked to quit and a second after any later ask, and its
// Spanish Power panel titled 15 s after it is started. fails names the commands that fail, by a
// piece of each.
type desktopGuest struct {
	cg               *checkGuest
	walls            string
	fails            []string
	noTitle          bool
	quits            int
	closeAt, spawned time.Duration
	titled, lastShut time.Duration
}

const desktopWalls = "/usr/share/backgrounds/construct/construct-dark.png\n/usr/share/backgrounds/construct/construct-light.png\n/usr/share/backgrounds/construct/construct-blue.png\n"

func (d *desktopGuest) answer(cmd string) (string, int) {
	now := d.cg.at()
	for _, f := range d.fails {
		if strings.Contains(cmd, f) {
			return "", 1
		}
	}
	switch {
	case strings.Contains(cmd, "ls /usr/share/backgrounds/construct/*.png"):
		return d.walls, 0
	case strings.Contains(cmd, "gdctl set"):
		scale := map[bool]string{true: "1.5", false: "2"}[strings.Contains(cmd, "--scale 1.5 ")]
		return "Monitor Virtual-1\nScale: " + scale + "\nactive\n", 0
	case strings.Contains(cmd, "[global.stage.width, global.stage.height]"):
		return "[480,300]", 0
	case strings.Contains(cmd, "?.request_quit(); true"):
		if d.quits++; d.quits == 1 {
			d.closeAt = now + 25*time.Second
		} else if d.spawned >= 0 {
			d.closeAt = min(d.closeAt, now+time.Second)
		}
		return "true", 0
	case strings.Contains(cmd, "?.get_windows().length ?? 0"):
		if now < d.closeAt {
			return "1", 0
		}
		if d.spawned >= 0 {
			d.lastShut = now
		}
		return "0", 0
	case strings.Contains(cmd, "gnome-control-center power"):
		d.spawned, d.closeAt = now, 1<<62
		return "", 0
	case strings.Contains(cmd, `lfAppWindow("org.gnome.Settings.desktop")?.get_title()`):
		if d.noTitle || d.spawned < 0 || now < d.spawned+15*time.Second {
			return `""`, 0
		}
		if d.titled < 0 {
			d.titled = now
		}
		return `"Energía"`, 0
	}
	return "", 0
}

// desktopViews shoots the desktop over each wallpaper but the default dark one, which the desktop
// view is, and over a flat grey, each once the shell has faded it in; puts the background back;
// shoots it at 150% and sets the run's scale again; and shoots Settings' Power panel in Spanish,
// started once Settings is gone and shot once its window has a title, quitting it after. A step
// that fails says so, and the views after it that need it are not shot.
func TestDesktopViews(t *testing.T) {
	sc := screen{960, 600, 2}
	run := func(t *testing.T, d *desktopGuest) (*checkGuest, time.Duration) {
		t.Helper()
		cg := newCheckGuest(t, func(cmd string) (string, int) { return d.answer(cmd) })
		d.cg, d.closeAt, d.spawned, d.titled = cg, 1<<62, -1, -1
		cg.screens = drawnScreen(t)
		var returned time.Duration
		cg.run(t, func() {
			start := time.Now()
			cg.r.desktopViews(cg.v, cg.g, cg.l, sc)
			returned = time.Since(start)
		})
		return cg, returned
	}
	passed := func(t *testing.T, cg *checkGuest, name string, want bool) result {
		t.Helper()
		x, found := checkOf(cg.r, name)
		if !found || x.ok != want {
			t.Errorf("%s: found %v, passed %v, want %v: %s", name, found, x.ok, want, x.detail)
		}
		return x
	}
	after := func(t *testing.T, what string, early, late, least time.Duration) {
		t.Helper()
		if late-early < least {
			t.Errorf("%s %v after, want %v", what, late-early, least)
		}
	}
	first := func(t *testing.T, cg *checkGuest, piece string) time.Duration {
		t.Helper()
		at, found := cg.first(piece)
		if !found {
			t.Errorf("never: %s", piece)
		}
		return at
	}

	t.Run("every view", func(t *testing.T) {
		d := &desktopGuest{walls: desktopWalls}
		cg, returned := run(t, d)
		if _, found := checkOf(cg.r, "view:desktop wallpapers"); found {
			t.Error("the wallpapers there said to be missing")
		}
		if _, found := checkOf(cg.r, "view:desktop-dark"); found || len(cg.events("screendump:desktop-dark")) != 0 {
			t.Error("the default dark wallpaper shot again")
		}
		for _, wall := range []string{"light", "blue"} {
			f := "/usr/share/backgrounds/construct/construct-" + wall + ".png"
			passed(t, cg, "view:desktop-"+wall, true)
			set := first(t, cg, "picture-uri 'file://"+f+"'")
			if !strings.Contains(cg.events("picture-uri 'file://" + f + "'")[0].cmd, "picture-uri-dark 'file://"+f+"'") {
				t.Errorf("%s set for one scheme only", wall)
			}
			after(t, "the "+wall+" wallpaper shot", set, first(t, cg, "screendump:desktop-"+wall), 3*time.Second)
			var spec struct{ About string }
			b, _ := os.ReadFile(filepath.Join(cg.r.dir, "desktop-"+wall+".json"))
			if err := json.Unmarshal(b, &spec); err != nil || !strings.HasPrefix(spec.About, "Both bars over the "+wall+" wallpaper") ||
				strings.Contains(spec.About, "a light wallpaper") != (wall == "light") {
				t.Errorf("desktop-%s is about %q (%v)", wall, spec.About, err)
			}
		}
		passed(t, cg, "view:desktop-plain", true)
		plain := first(t, cg, "primary-color '"+plainDesktop+"'")
		after(t, "the flat colour shot", plain, first(t, cg, "screendump:desktop-plain"), 3*time.Second)
		var reset time.Duration
		for _, k := range []string{"picture-uri", "picture-uri-dark", "picture-options", "color-shading-type", "primary-color"} {
			at := first(t, cg, "gsettings reset org.gnome.desktop.background "+k)
			after(t, k+" reset", first(t, cg, "screendump:desktop-plain"), at, 0)
			reset = max(reset, at)
		}
		scaled := first(t, cg, "--scale 1.5 ")
		after(t, "150% asked", reset, scaled, 2*time.Second)
		passed(t, cg, "view:"+lfScaledDesktop, true)
		after(t, "150% shot", scaled, first(t, cg, "screendump:"+lfScaledDesktop), 4*time.Second)
		passed(t, cg, "view:"+lfScaledDesktop+" restored", true)
		after(t, "the run's scale asked again", first(t, cg, "screendump:"+lfScaledDesktop), first(t, cg, "--scale 2 "), 0)
		restored := cg.events("[global.stage.width, global.stage.height]")
		if len(restored) == 0 {
			t.Fatal("the run's stage never waited for")
		}
		quit := cg.events("?.request_quit(); true")
		after(t, "Settings asked to quit", restored[len(restored)-1].at, quit[0].at, 3*time.Second)
		after(t, "Spanish Settings started", quit[0].at, d.spawned, 25*time.Second)
		x := passed(t, cg, "view:panel-power-es", true)
		if x.detail != "window Energía" {
			t.Errorf("panel-power-es: %q", x.detail)
		}
		after(t, "the Spanish panel shot", d.titled, first(t, cg, "screendump:panel-power-es"), 3*time.Second)
		if last := quit[len(quit)-1].at; len(quit) < 2 || last < first(t, cg, "screendump:panel-power-es") {
			t.Error("Spanish Settings left open")
		}
		after(t, "desktopViews returned", d.lastShut, returned, 2*time.Second)
	})

	t.Run("no wallpaper", func(t *testing.T) {
		for _, d := range []*desktopGuest{{walls: ""}, {walls: desktopWalls, fails: []string{"ls /usr/share/backgrounds"}}} {
			cg, _ := run(t, d)
			passed(t, cg, "view:desktop wallpapers", false)
		}
	})

	t.Run("steps that fail", func(t *testing.T) {
		d := &desktopGuest{walls: desktopWalls, fails: []string{"construct-blue.png", "primary-color '" + plainDesktop, "--scale 1.5 "}}
		cg, _ := run(t, d)
		passed(t, cg, "view:desktop-light", true)
		passed(t, cg, "view:desktop-blue", false)
		passed(t, cg, "view:desktop-plain", false)
		if x, found := checkOf(cg.r, "view:"+lfScaledDesktop); !found || !x.skipped {
			t.Errorf("150%% refused: %+v", x)
		}
		if _, found := checkOf(cg.r, "view:"+lfScaledDesktop+" restored"); found || len(cg.events("screendump:"+lfScaledDesktop)) != 0 {
			t.Error("a scale never set shot and set back")
		}
		d = &desktopGuest{walls: desktopWalls, fails: []string{"--scale 2 "}}
		cg, _ = run(t, d)
		passed(t, cg, "view:"+lfScaledDesktop+" restored", false)
	})

	t.Run("Settings in Spanish", func(t *testing.T) {
		d := &desktopGuest{walls: desktopWalls, fails: []string{"gnome-control-center power"}}
		cg, _ := run(t, d)
		passed(t, cg, "view:panel-power-es", false)
		quit := cg.events("?.request_quit(); true")
		if len(cg.events("screendump:panel-power-es")) != 0 || quit[len(quit)-1].at > first(t, cg, "gnome-control-center power") {
			t.Error("a panel never started shot or quit")
		}
		d = &desktopGuest{walls: desktopWalls, noTitle: true}
		cg, _ = run(t, d)
		passed(t, cg, "view:panel-power-es", false)
	})
}
