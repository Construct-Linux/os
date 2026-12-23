package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/lock"
	"github.com/Construct-Linux/os/internal/needle"
	"github.com/Construct-Linux/os/internal/pixels"
	"github.com/Construct-Linux/os/internal/qemu"
)

// app is one scenario: the desktop file GNOME Shell launches, and how long its first window may
// take to appear.
type app struct {
	id      string
	timeout time.Duration
}

// apps is what "usable" means, as a list the harness checks: each must be installed, open a
// window, and leave no core dump behind.
var apps = []app{
	{"com.mitchellh.ghostty.desktop", 20 * time.Second},
	// Ghostty in the Wolfi container, which systemChecks made before. Its quit is asked as every
	// app's: Ghostty closes at the container shell's prompt without asking only when that shell
	// runs Ghostty's integration (usr/share/construct/distrobox/ghostty.sh).
	{"io.github.construct_linux.Wolfi.desktop", 20 * time.Second},
	{"code.desktop", 40 * time.Second},
	{"org.gnome.Settings.desktop", 30 * time.Second},
	{"org.gnome.Nautilus.desktop", 30 * time.Second},
	{"org.gnome.TextEditor.desktop", 20 * time.Second},
	{"org.gnome.Calculator.desktop", 20 * time.Second},
	{"org.gnome.Loupe.desktop", 20 * time.Second},
	{"org.gnome.SystemMonitor.desktop", 20 * time.Second},
	{"org.gnome.DiskUtility.desktop", 20 * time.Second},
	{"org.gnome.Showtime.desktop", 30 * time.Second},
	{"org.gnome.Decibels.desktop", 30 * time.Second},
	{"org.gnome.Music.desktop", 30 * time.Second},
	{"org.gnome.clocks.desktop", 20 * time.Second},
	{"org.gnome.Weather.desktop", 30 * time.Second},
	{"org.gnome.Characters.desktop", 20 * time.Second},
	{"org.gnome.font-viewer.desktop", 20 * time.Second},
	{"org.gnome.baobab.desktop", 20 * time.Second},
	{"org.gnome.Logs.desktop", 20 * time.Second},
	{"org.gnome.Contacts.desktop", 30 * time.Second},
	{"org.gnome.Maps.desktop", 30 * time.Second},
	{"org.gnome.Connections.desktop", 20 * time.Second},
	{"org.gnome.Software.desktop", 60 * time.Second},
	{"org.gnome.Papers.desktop", 20 * time.Second},
	{"org.gnome.Calendar.desktop", 30 * time.Second},
	// Construct's own app: its security keys page, the first, with none added.
	{"io.github.construct_linux.Construct.desktop", 20 * time.Second},
	{"firefox.desktop", 60 * time.Second},
	{"com.google.Chrome.desktop", 60 * time.Second},
	// Last: it asks for the camera, a shell dialog over whatever opens after it.
	{"org.gnome.Snapshot.desktop", 30 * time.Second},
}

// panels are Settings' pages a person reaches first; each is opened by name and screenshotted.
var panels = []string{"wifi", "network", "bluetooth", "display", "sound", "power", "keyboard", "users", "system"}

func test(args []string) error {
	fl := flag.NewFlagSet("test", flag.ExitOnError)
	only := fl.String("only", "", "comma-separated scenario names (app ids, panel:<name>, "+strings.Join(scenarios, ", ")+"); all but shortcuts by default")
	stick := fl.Bool("usb", false, "boot the USB disk (task usb -- -test) as a machine does, instead of the ext4 test disk")
	needles := fl.String("needles", "", "a checkout of github.com/Construct-Linux/needles: every screenshot is compared with its needle")
	_ = fl.Parse(args)
	sc := screenX9

	d, err := qemu.LockDir(out)
	if err != nil {
		return err
	}
	defer d.Unlock()
	// The boot check's seconds are the boot's.
	start := time.Now()
	dir := harness.TestDir
	prev, err := keepLast(dir)
	if err != nil {
		return err
	}
	_, pub, err := testKey()
	if err != nil {
		return err
	}
	m, err := testMachine(d, vmMemory, pub, *stick)
	if err != nil {
		return err
	}
	m.Width, m.Height = sc.W, sc.H
	v, err := m.Start()
	if err != nil {
		return err
	}
	// A stick boots as a machine does, firmware, systemd-boot and Plymouth: it is filmed from the
	// start until the shell has started, for what the person sees on the way (lf.go, filmReport).
	var reel *film
	if *stick {
		reel = startFilm(v.Screendump, filepath.Join(dir, "film"))
	}
	g, err := answer(v, 4*time.Minute)
	if err != nil {
		if reel != nil {
			reel.stop()
			return fmt.Errorf("%w; its boot, filmed: %s", err, filepath.Join(dir, "film"))
		}
		return err
	}
	defer v.Stop()

	r := &report{dir: dir, user: &account.Live, scale: sc.Scale, last: start}
	r.add("boot", true, "sshd over vsock answered")
	g.startMemWatch()
	shellErr := g.waitShell(3 * time.Minute)
	var bootMark *[2]float64
	if reel != nil {
		bootMark = r.filmReport(reel.stop(), reel.failed)
	} else {
		r.skip("boot film", "the ext4 test disk boots its kernel without Plymouth: task test:usb films the boot")
	}
	if shellErr != nil {
		r.add("shell", false, shellErr.Error())
		_ = v.PNG(filepath.Join(dir, "shell.png"))
		r.write(g)
		return errors.New("GNOME Shell never answered Eval")
	}
	r.add("shell", true, "org.gnome.Shell.Eval answers in unsafe mode")
	// The session at the screen's scale before any view is shot: GDM and the session's first
	// frames are at mutter's own choice, which QEMU's EDID (100 dpi) makes 100%.
	r.sessionScreen(g, sc)
	l := newLF(r, v, g)
	l.bootMark = bootMark
	// The run takes longer than GNOME's idle delay: with the display blanked, every screenshot
	// after it is a black "Display output is not active".
	_, _ = g.run(asLive+`gsettings set org.gnome.desktop.session idle-delay 0`, "")
	// The overview's search orders each group's apps by how long each was focused, which the
	// run's own windows set by how fast they drew: Firefox and Chrome traded places run to run.
	// Unrecorded, the order is the search's own.
	_, _ = g.run(asLive+`gsettings set org.gnome.desktop.privacy remember-app-usage false`, "")
	_, _ = g.eval(`Main.overview.hide(); true`)
	g.shellUntil(time.Second, overviewHidden)
	// -only runs the scenarios it names and nothing else that can be left out: the session's own
	// checks (system) and its measurement at rest (idle) took a third of a run that wanted a few
	// views (a design review's capture). The desktop's view and the boot's are always taken.
	want, unknown := parseOnly(*only)
	for _, n := range unknown {
		r.add("-only "+n, false, "no app, panel:<name> or scenario ("+strings.Join(scenarios, ", ")+") is called that")
	}
	if want.runs("installer") {
		r.installer(v, g, l, *stick)
	}
	if want.runs("system") {
		// Before the desktop is shot: the stick's icon is gone again by then.
		r.keyd(v, g)
		r.usbStick(v, g)
		r.appFolder(g)
		r.screenReader(g)
		// The live user's login keyring has no password (construct live): a secret is kept and read
		// back with no prompt. A plaintext keyring reads as locked until something uses it, so the
		// check does what an app does; a prompt would hang it until the timeout.
		keyring, _ := g.run(keyringRoundTrip(account.Live.Name, account.Live.UID), "")
		r.add("the login keyring is open", strings.TrimSpace(keyring) == "kept", oneLine(keyring))
		if *stick {
			r.secureBoot(g)
			r.dbxCurrent(g)
			r.efiPrograms(g)
			r.loaderCache(g)
		}
	}
	l.shot(viewMeta{"desktop", needle.GroupDesktop,
		"The desktop at login over the default dark wallpaper: both bars opaque g with their ring, the top bar a 36 px pill 6 px from the edge, its text Adwaita Sans 400, and no accent",
		[]string{"S1", "SP2", "R1", "T2", "E2"}}, (*lf).viewDesktop)
	if want.runs("system") {
		r.systemChecks(g)
	}
	// With the desktop up and nothing asked of it yet: what it does by itself.
	if want.runs("idle") {
		r.idle(g)
	}
	// Every view from here is shot at viewsTime and with the bar's readings held: Calendar's
	// month is the views' month, and the date menu hangs under a clock that stays where it was.
	if err := g.fixClock(); err != nil {
		r.add("views' clock", false, "at "+viewsTime+": "+err.Error())
	}
	if err := g.holdReadings(); err != nil {
		r.add("views' readings", false, err.Error())
	}
	r.appsAndPanels(g, l, want)
	if want.runs("views") {
		r.gtkViews(v, g, l, false)
		r.gtkViews(v, g, l, true)
		r.shellViews(v, g, l)
		r.unlockLeaves(v, g)
		// Every lock and unlock remakes the date menu's calendar event source and destroys the one
		// before, however far its D-Bus proxy got: two in a row destroy one still initializing,
		// what a slow machine's lock soon after an unlock does by chance, and the shell log check
		// reads what that leaves (recipes/gnome-shell's calendar patch).
		_, _ = g.eval(`const dm = Main.panel.statusArea.dateMenu; dm._sessionUpdated(); dm._sessionUpdated(); true`)
		r.desktopViews(v, g, l, sc)
		l.guestLook()
	}
	// After the views: the radios it adds put a Wi-Fi toggle in quick settings, which their
	// needles do not have.
	if want.runs("wifi") {
		r.wifi(g, l)
	}
	l.finish()
	if want.runs("type") {
		r.typeMatrix(v, g, l)
	}
	// After the views: the layout it switches to would be the views' too.
	if want.runs("input") {
		r.deadKeys(v, g)
	}
	// Only when named: a measurement of what each chord does in each kind of application, the
	// baseline the Super layer's design is checked against, not a check of its own yet.
	if want["shortcuts"] {
		r.shortcuts(v, g)
	}
	// After every view: the recording's errors - PipeWire refusing the DMA-BUF formats a VM
	// without a GPU cannot give (withoutCastFormats) - are in the journal Logs shows.
	if want.runs("system") {
		r.screencast(g)
		if *stick {
			r.etcCopies(g)
		}
	}
	// What the run needed, before the bench asks for more than there is.
	r.memory(g)
	r.console(g)
	r.diagnose(g)
	if want.runs("bench") {
		r.bench(g)
	}
	if want.runs("suspend") {
		r.suspend(v, g)
	}
	r.compareNeedles(*needles)
	err = r.write(g)
	fmt.Print(compareRuns(prev, dir))
	return err
}

// appsAndPanels opens each app and Settings panel want names (every one when it names none), shoots
// it and checks its surfaces: test's, and theme-dev's on a machine dev-up left running.
func (r *report) appsAndPanels(g *guest, l *lf, want wanted) {
	for _, a := range apps {
		if !want.runs(a.id) {
			continue
		}
		ok, detail := g.runApp(a)
		r.add(a.id, ok, detail)
		// Software opens on Explore, whose banner and picks are Flathub's of the day: the view
		// would differ from its needle every day. Its Installed page is what the image carries.
		if a.id == "org.gnome.Software.desktop" && ok {
			_, _ = g.run(asLive+`timeout 10 gnome-software --mode=installed`, "")
		}
		// A window exists before it is drawn: Software loads its catalogue, Calendar its sources,
		// Maps its tiles. The screenshot is what a person sees a few seconds in.
		time.Sleep(5 * time.Second)
		l.shot(appView(a.id), nil)
		l.app(a.id, strings.TrimSuffix(a.id, ".desktop"))
		r.add(a.id+" quit", g.quitApp(a.id), "its windows gone, so it covers no view after")
		// A shell dialog an app left open - the camera permission Snapshot asks for - outlives the
		// app and would cover every screenshot after it.
		_, _ = g.eval(`Main.layoutManager.modalDialogGroup.get_children().forEach(d => d.close?.()); true`)
		g.shellUntil(2*time.Second, `Main.layoutManager.modalDialogGroup.get_n_children() === 0`)
	}
	for _, p := range panels {
		if !want.runs("panel:" + p) {
			continue
		}
		ok, detail := g.runPanel(p)
		r.add("panel:"+p, ok, detail)
		l.shot(viewMeta{"panel-" + p, needle.GroupSettings,
			"Settings' " + p + " panel, among the pages a person reaches first: a dark window's sidebar, rows and preference groups",
			[]string{"S3", "TY4", "TY5"}}, nil)
	}
	g.quitApp(settingsApp)
}

// scenarios are what -only names besides an app's id and a panel:<name>. shortcuts, a measurement
// and not a check, runs only when named.
var scenarios = []string{"views", "installer", "system", "idle", "type", "input", "shortcuts", "bench", "suspend", "wifi"}

// wanted are the scenarios -only names: every one when it names none.
type wanted map[string]bool

// runs says whether the run takes the scenario name.
func (w wanted) runs(name string) bool { return len(w) == 0 || w[name] }

// parseOnly is the scenarios -only names, all when it names none, and those of its names nothing
// answers to: such a name would run nothing, and pass.
func parseOnly(only string) (want wanted, unknown []string) {
	want = wanted{}
	for _, n := range strings.Split(only, ",") {
		if n != "" {
			want[n] = true
		}
	}
	known := map[string]bool{}
	for _, n := range scenarios {
		known[n] = true
	}
	for _, a := range apps {
		known[a.id] = true
	}
	for _, p := range panels {
		known["panel:"+p] = true
	}
	for n := range want {
		if !known[n] {
			unknown = append(unknown, n)
		}
	}
	slices.Sort(unknown)
	return want, unknown
}

// systemChecks are the machine's own checks, each independent of the others and of the views:
// its services, network, settings and tools, as the live session finds them.
func (r *report) systemChecks(g *guest) {
	sinks, err := g.run(asLive+`wpctl status 2>&1 | sed -n '/Sinks:/,/Sources:/p'`, "")
	r.add("audio", err == nil && strings.Contains(sinks, "Built-in Audio"), oneLine(sinks)+errText(err))
	// scx_loader loads the scheduler at boot, after its BPF program is verified: seconds on a
	// slow machine, so it is given until the loader has it. A scheduler not up by then, or down
	// again, leaves the loader's log beside the failed units' (units/scx_loader.service.log).
	var sched string
	up := until(45*time.Second, 2*time.Second, func() bool {
		sched, err = g.run("cat /sys/kernel/sched_ext/state /sys/kernel/sched_ext/root/ops 2>&1", "")
		return err == nil && strings.HasPrefix(sched, "enabled")
	})
	r.add("sched_ext", up, oneLine(sched)+errText(err))
	if !up {
		log, _ := g.run("journalctl -b --no-pager -o short-monotonic -u scx_loader.service | tail -n 80; journalctl -b -k --no-pager -o short-monotonic | grep -i sched_ext", "")
		r.save(filepath.Join("units", "scx_loader.service.log"), log)
	}
	// scx_loader runs it (etc/scx_loader.toml), and answers which over its bus.
	loader, err := g.run(`scxctl get 2>&1`, "")
	r.add("scx_loader runs lavd", err == nil && strings.Contains(strings.ToLower(loader), "running lavd"), oneLine(loader)+errText(err))
	for _, e := range g.extensions() {
		r.add("extension "+e.uuid, e.ok(), e.detail())
	}
	ok, detail := g.notifications()
	r.add("notifications", ok, detail)
	if res, err := g.run(`getent hosts dl.flathub.org`, ""); err == nil && strings.TrimSpace(res) != "" {
		r.add("dns", true, oneLine(res))
	} else {
		diag, _ := g.run(`ls -l /etc/resolv.conf; echo ---; cat /etc/resolv.conf; echo ---; ls -l /run/NetworkManager/ 2>&1; cat /run/NetworkManager/resolv.conf 2>&1; echo ---; systemctl is-active systemd-resolved; resolvectl status 2>&1 | head -20; echo ---; NetworkManager --print-config 2>/dev/null | grep -A3 -i '^\[main\]'; nmcli dev show 2>&1 | grep -i dns`, "")
		r.save("dns.txt", diag)
		r.add("dns", false, "no answer for dl.flathub.org; see dns.txt")
	}
	// What waits for a person does not start with the machine: Docker and containerd come up when
	// docker's socket is first used, and nothing has used it yet.
	idle, _ := g.run(`systemctl is-active docker.service containerd.service`, "")
	r.add("on demand only", len(strings.Fields(idle)) == 2 && !slices.Contains(strings.Fields(idle), "active"), oneLine(idle))
	// The default terminal, as GLib and the session's "open a terminal" find it.
	term, _ := g.run(asLive+`xdg-terminal-exec --print-id 2>&1`, "")
	r.add("default terminal", strings.Contains(term, "com.mitchellh.ghostty.desktop"), oneLine(term))
	// A machine nobody named is os-release's DEFAULT_HOSTNAME, whatever the network says: on a
	// network whose DNS names every address (AWS's, on the release builder) NetworkManager renamed
	// it, so its mode is checked too, which a network that answers nothing would never show.
	name, err := g.run(`hostnamectl hostname; NetworkManager --print-config | grep -x 'hostname-mode=none'`, "")
	r.add("the computer's default name", err == nil && strings.HasPrefix(name, "construct\n") && strings.Contains(name, "hostname-mode=none"),
		"hostname: "+oneLine(name)+errText(err))
	// .local names go through avahi, the one mDNS stack (nss-mdns): its own resolves, and nothing
	// else holds port 5353.
	local, err := g.run(`getent hosts "$(hostname).local"; ss -Hulnp 'sport = :5353' | grep -o 'users:(("[^"]*' | sort -u`, "")
	r.add("mdns", err == nil && strings.Contains(local, "construct.local") && strings.Contains(local, `"avahi-daemon`) && !strings.Contains(local, `"systemd-resolve`), oneLine(local)+errText(err))
	// The memory, writeback and network settings (usr/lib/sysctl.d/70-construct.conf, zram,
	// THP), as the running kernel has them; and the qdisc the network's interface was given when it
	// came up, fq - a multiqueue one's under mq - which a default_qdisc set after it would not be.
	tune, _ := g.run(`swapon --show=NAME,TYPE --noheadings | tr -s ' ' | tr '\n' ';'; `+
		`sysctl -n vm.swappiness vm.page-cluster vm.vfs_cache_pressure vm.dirty_bytes net.core.default_qdisc net.ipv4.tcp_congestion_control kernel.nmi_watchdog | tr '\n' ' '; `+
		`cat /sys/kernel/mm/transparent_hugepage/defrag /sys/module/zswap/parameters/enabled | tr '\n' ' '`, "")
	r.add("memory and network settings", strings.Contains(tune, "/dev/zram0 partition;") &&
		strings.Contains(tune, "150 0 50 268435456 fq bbr 0") && strings.Contains(tune, "[defer+madvise]") && strings.HasSuffix(strings.TrimSpace(tune), "N"), oneLine(tune))
	// /tmp is RAM, as zram's swap is: a quarter of it (tmp.mount.d), and what is left there goes
	// after three days (etc/tmpfiles.d/tmp.conf).
	tmp, err := g.run(`{ stat -f -c '%T %b %S' /tmp; grep '^MemTotal:' /proc/meminfo; } | awk 'NR==1 {print $1; s=$2*$3} NR==2 {printf "%.2f of RAM\n", s/($2*1024)}'; `+
		`systemd-tmpfiles --cat-config | grep '^q /tmp '`, "")
	r.add("/tmp: a quarter of RAM, kept three days", err == nil && tmp == "tmpfs\n0.25 of RAM\nq /tmp 1777 root root 3d\n", oneLine(tmp)+errText(err))
	ping, err := g.run(`runuser -u nobody -- ping -c1 -W2 127.0.0.1`, "")
	r.add("ping without root", err == nil && strings.Contains(ping, "1 received"), oneLine(ping)+errText(err))
	qdisc, err := g.run(`tc qdisc show dev "$(ip route show default | awk '{print $5; exit}')"`, "")
	r.add("the network's interface is queued by fq", err == nil && strings.Contains(qdisc, "qdisc fq ") && !strings.Contains(qdisc, "fq_codel"), oneLine(qdisc)+errText(err))
	// The fonts' cache baked into /usr is the one fontconfig takes: a program with no cache of its
	// own to write (nobody's home is /) finds every font without scanning, and says nothing. With
	// a cache the times of the root's font directories did not match, each app scanned and tried
	// to write one ("Fontconfig error: No writable cache directories").
	fonts, err := g.run(`runuser -u nobody -- env -i fc-match sans-serif 2>&1`, "")
	r.add("the fonts' cache is the root's", err == nil && !strings.Contains(fonts, "Fontconfig") && strings.Contains(fonts, "Adwaita Sans"), oneLine(fonts)+errText(err))
	// Two tmpfiles.d lines for one path: the later one is ignored, and logged at every boot.
	dup, _ := g.run(`journalctl -b -o cat -t systemd-tmpfiles | grep 'Duplicate line' | sort -u`, "")
	r.add("tmpfiles.d declares each path once", strings.TrimSpace(dup) == "", oneLine(dup))
	// Tailscale's agent runs, waiting for someone to log in (no tailnet in the harness).
	ts, _ := g.run(`systemctl is-active tailscaled; tailscale status --json 2>/dev/null | grep -o '"BackendState": *"[A-Za-z]*"'`, "")
	r.add("tailscale", strings.HasPrefix(ts, "active") && strings.Contains(ts, "NeedsLogin"), oneLine(ts))
	// What it logs stays here, and a retry loop does not fill the journal (tailscaled.service.d).
	tsLogs, err := g.run(`tr '\0' '\n' < /proc/$(systemctl show -P MainPID tailscaled)/environ | grep '^TS_NO_LOGS'; systemctl show -p LogRateLimitBurst tailscaled`, "")
	r.add("tailscale logs nowhere else", err == nil && strings.Contains(tsLogs, "TS_NO_LOGS_NO_SUPPORT=true") && strings.Contains(tsLogs, "LogRateLimitBurst=100"), oneLine(tsLogs)+errText(err))
	// The firewall: a server listening on every address answers this machine, and not another on
	// the network - a network namespace behind a veth stands in for one, its packets arriving on an
	// interface that is neither loopback nor a container's bridge.
	fw, _ := g.run(`nft list chain inet construct input | grep -c 'policy drop'; `+
		`ip netns add fwtest && ip link add fw0 type veth peer name fw1 netns fwtest && `+
		`ip addr add 10.99.0.1/24 dev fw0 && ip link set fw0 up && `+
		`ip -n fwtest addr add 10.99.0.2/24 dev fw1 && ip -n fwtest link set fw1 up && `+
		// Python takes its time to listen: the local answer is waited for, up to ten seconds, in
		// the script that started the server and stops it.
		`{ python3 -m http.server 8765 --bind 0.0.0.0 >/dev/null 2>&1 & p=$!; l=7; `+
		`for i in $(seq 20); do curl -s -o /dev/null -m 1 http://127.0.0.1:8765/ && { l=0; break; }; sleep 0.5; done; echo local=$l; `+
		`ip netns exec fwtest curl -s -o /dev/null -m 3 http://10.99.0.1:8765/; echo network=$?; kill $p; }; `+
		`ip netns del fwtest`, "")
	r.add("firewall", strings.HasPrefix(fw, "1\n") && strings.Contains(fw, "local=0") && strings.Contains(fw, "network=28"), oneLine(fw))
	sshOn, sshErr := g.run(sshOnNetworkScript, "")
	r.add("ssh on the network", sshErr == nil && sshOnNetworkOK(sshOn), oneLine(sshOn)+errText(sshErr))
	// An SSH login is a logind session (openssh-pam-config): what it runs is in a scope of its own
	// that systemd-oomd can kill alone, not in sshd's unit with every other connection. The
	// harness's own login, over vsock, is one.
	sess, err := g.run(`cat /proc/self/cgroup; loginctl show-session "$XDG_SESSION_ID" -p Service --value`, "")
	r.add("an ssh login is a session", err == nil && sshLoginIsSession(sess), oneLine(sess)+errText(err))
	// A rule the person adds (construct firewall allow) opens a port to a network and no other,
	// counted under its name, and deny takes it back with its file.
	allow, _ := g.run(`ip netns add fwrule && ip link add fr0 type veth peer name fr1 netns fwrule && `+
		`ip addr add 10.98.0.1/24 dev fr0 && ip link set fr0 up && ip -n fwrule addr add 10.98.0.2/24 dev fr1 && ip -n fwrule link set fr1 up && `+
		`{ python3 -m http.server 8766 --bind 0.0.0.0 >/dev/null 2>&1 & p=$!; for i in $(seq 20); do curl -s -o /dev/null -m 1 http://127.0.0.1:8766/ && break; sleep 0.5; done; `+
		`construct firewall allow 8766/tcp from 10.98.0.0/24 >/dev/null; echo allow=$?; `+
		`ip netns exec fwrule curl -s -o /dev/null -m 3 http://10.98.0.1:8766/; echo opened=$?; `+
		`construct firewall status | grep -c 'allow-8766-tcp-from-10.98.0.0_24.*8766/tcp from 10.98.0.0/24'; `+
		`construct firewall deny allow-8766-tcp-from-10.98.0.0_24 >/dev/null; echo deny=$?; `+
		`ip netns exec fwrule curl -s -o /dev/null -m 3 http://10.98.0.1:8766/; echo closed=$?; test -e /etc/nftables.d/allow-8766-tcp-from-10.98.0.0_24.nft; echo file=$?; kill $p; }`, "")
	r.add("firewall rule", strings.Contains(allow, "allow=0\nopened=0\n1\ndeny=0\nclosed=28\nfile=1"), oneLine(allow))
	// A scan: fifteen connections to closed ports from the network side in seconds, and the
	// source is held in the scanners set, logged once as a scan where construct firewall log and
	// status show it, and let go by unblock.
	scan, _ := g.run(`for p in $(seq 9001 9015); do ip netns exec fwrule timeout 0.3 bash -c "echo > /dev/tcp/10.98.0.1/$p" 2>/dev/null; done; sleep 1; `+
		`nft list set inet construct scanners | grep -c '10.98.0.2'; `+
		`journalctl -k -b -q -o cat -g 'construct-fw scan: ' | grep -c 'SRC=10.98.0.2'; `+
		`construct firewall log | grep -c 'scan from 10.98.0.2'; construct firewall status | grep -c '^holding 10.98.0.2 as a scanner'; `+
		`construct firewall unblock 10.98.0.2 >/dev/null; echo unblock=$?; nft list set inet construct scanners | grep -c '10.98.0.2'; ip netns del fwrule`, "")
	r.add("firewall scan", strings.HasPrefix(scan, "1\n1\n1\n1\nunblock=0\n0"), oneLine(scan))
	// The session was told (construct firewall watch), and the notice goes, or the views measured
	// after this one would show it.
	var told []string
	until(10*time.Second, time.Second, func() bool {
		told = nil
		err := g.evalJSON(`return Main.messageTray.getSources().flatMap(s => s.notifications.map(n => n.title));`, &told)
		return err == nil && slices.Contains(told, "Someone is scanning this computer")
	})
	r.add("firewall scan notice", slices.Contains(told, "Someone is scanning this computer"), strings.Join(told, "; "))
	// The notice is the Firewall entry's, so GNOME keeps a policy for it alone, and a click on it
	// opens the Construct app (on its Firewall page).
	var noticeApp string
	_ = g.evalJSON(`return Main.messageTray.getSources().find(s => s.notifications.some(n => n.title === "Someone is scanning this computer"))?.policy.id ?? "";`, &noticeApp)
	_, _ = g.eval(`Main.messageTray.getSources().flatMap(s => s.notifications).find(n => n.title === "Someone is scanning this computer")?.activate(); true`)
	opened := until(20*time.Second, time.Second, func() bool { return g.windows("io.github.construct_linux.Construct.desktop") > 0 })
	quit := g.quitApp("io.github.construct_linux.Construct.desktop")
	_, _ = g.eval(`Main.messageTray.getSources().forEach(s => s.destroy())`)
	r.add("firewall notice opens its page", noticeApp == "io.github.construct_linux.Firewall" && opened && quit,
		fmt.Sprintf("app %q, window opened %v, quit %v", noticeApp, opened, quit))
	// Turned off as Settings or the Firewall page turn it off, a scan from another source is logged
	// and held as before, and no notice comes. The shell keeps a muted app's notice, to show once it
	// is turned on again: it is taken back first.
	const policy = `org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/io-github-construct-linux-firewall/`
	muted, _ := g.run(asLive+`gsettings set `+policy+` enable false; `+
		`ip netns add fwmute && ip link add fm0 type veth peer name fm1 netns fwmute && `+
		`ip addr add 10.97.0.1/24 dev fm0 && ip link set fm0 up && ip -n fwmute addr add 10.97.0.2/24 dev fm1 && ip -n fwmute link set fm1 up && `+
		`for p in $(seq 9001 9015); do ip netns exec fwmute timeout 0.3 bash -c "echo > /dev/tcp/10.97.0.1/$p" 2>/dev/null; done; sleep 3; `+
		`construct firewall log --json | grep -c '"scan":true,"source":"10.97.0.2"'; `+
		`construct firewall unblock 10.97.0.2 >/dev/null; ip netns del fwmute`, "")
	var mutedTold []string
	_ = g.evalJSON(`return Main.messageTray.getSources().flatMap(s => s.notifications.map(n => n.title));`, &mutedTold)
	// On again for every view and boot after this one: the disk keeps the live user's dconf.
	unmuted, _ := g.run(asLive+`gdbus call --session --dest org.gtk.Notifications --object-path /org/gtk/Notifications `+
		`--method org.gtk.Notifications.RemoveNotification io.github.construct_linux.Firewall scan >/dev/null; `+
		asLive+`gsettings reset `+policy+` enable; `+asLive+`gsettings get `+policy+` enable`, "")
	r.add("firewall notice silenced", strings.HasPrefix(muted, "1") && !slices.Contains(mutedTold, "Someone is scanning this computer") && strings.TrimSpace(unmuted) == "true",
		oneLine(muted)+" told: "+strings.Join(mutedTold, "; ")+"; on again: "+oneLine(unmuted))
	dock, err := g.run(asLive+`docker run --rm cgr.dev/chainguard/wolfi-base echo container-ran 2>&1`, "")
	r.save("docker.txt", dock)
	r.add("docker", err == nil && strings.Contains(dock, "container-ran"), lastLine(dock))
	// A port Docker publishes without an address is this machine's (etc/docker/daemon.json).
	published, err := g.run(`c=$(`+asLive+`docker run -d --rm -p 8766:8080 cgr.dev/chainguard/wolfi-base sleep 30) && `+asLive+`docker port "$c"; `+asLive+`docker rm -f "$c" >/dev/null 2>&1`, "")
	r.add("docker publishes on loopback", err == nil && strings.Contains(published, "127.0.0.1:8766") && !strings.Contains(published, "0.0.0.0"), oneLine(published))
	// NetworkManager's Wi-Fi is wpa_supplicant, started by the bus when it is asked for: a VM has
	// no Wi-Fi card to join a network with, but the supplicant must be there to be started.
	wifi, err := g.run(`busctl call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus StartServiceByName su fi.w1.wpa_supplicant1 0 2>&1`, "")
	r.add("wifi supplicant", err == nil && strings.HasPrefix(strings.TrimSpace(wifi), "u "), oneLine(wifi)+errText(err))
	// Bluetooth, the same way: bluetoothd starts only with an adapter, which a VM has not, but the
	// bus must know how to start it (Wolfi's bluez came without its unit and activation file).
	bt, err := g.run(`busctl --system list --activatable --no-legend | awk '{print $1}' | grep -x org.bluez`, "")
	r.add("bluetooth service", err == nil && strings.TrimSpace(bt) == "org.bluez", oneLine(bt)+errText(err))
	// Video on the GPU: the VM has no Intel GPU to decode with, but Iris Xe's driver must be where
	// libva looks, and GStreamer must load its va plugin.
	va, err := g.run(`test -f /usr/lib/dri/iHD_drv_video.so && gst-inspect-1.0 va 2>&1 | grep -m1 Filename`, "")
	r.add("vaapi", err == nil && strings.Contains(va, "libgstva.so"), oneLine(va)+errText(err))
	// Visual Studio Code: its command line answers (it needs no display).
	code, err := g.run(asLive+`code --version 2>&1 | head -1`, "")
	r.add("vscode", err == nil && strings.HasPrefix(strings.TrimSpace(code), "1."), oneLine(code)+errText(err))
	// Printing: cupsd starts when asked, through its socket.
	lp, err := g.run(`lpstat -r 2>&1`, "")
	r.add("printing", err == nil && strings.Contains(lp, "scheduler is running"), oneLine(lp)+errText(err))
	// Firmware and the system's own updates, which GNOME Software reaches over the bus.
	bus, err := g.run(`busctl --system list --activatable --no-legend | awk '{print $1}' | grep -xE 'org.freedesktop.fwupd|org.freedesktop.sysupdate1' | sort | tr '\n' ' '`, "")
	r.add("updates services", err == nil && strings.TrimSpace(bus) == "org.freedesktop.fwupd org.freedesktop.sysupdate1", oneLine(bus)+errText(err))
	// What polkitd answers the session's shell, with the details systemd-sysupdated gives it: the
	// host target, the followed channel, updates with no password, another target asks for an
	// administrator. pkcheck exits 0 for yes and 2 for a password.
	pk, err := g.run(`p=$(pgrep -u live -o -x gnome-shell) && for t in host/host component/stable component/testing; do `+
		`pkcheck --action-id org.freedesktop.sysupdate1.update --process $p --detail class ${t%/*} --detail name ${t#*/} >/dev/null 2>&1; echo $t=$?; done`, "")
	r.add("only the followed channel updates without a password", err == nil &&
		strings.Join(strings.Fields(pk), " ") == "host/host=0 component/stable=2 component/testing=2", oneLine(pk)+errText(err))
	// A laptop's sensors, which a VM has not: iio-sensor-proxy starts when udev finds one.
	laptop, err := g.run(`grep -l iio-sensor-proxy.service /usr/lib/udev/rules.d/*.rules`, "")
	r.add("laptop services", err == nil && strings.Contains(laptop, "80-iio-sensor-proxy.rules"), oneLine(laptop)+errText(err))
	// The services that read what the network says, sandboxed (their 20-sandbox.conf): they run,
	// and systemd rates their exposure as it was measured when they were (1.6 and 1.3).
	sandboxed, err := g.run(`systemctl start geoclue.service; for u in cups-browsed geoclue; do `+
		`echo $u $(systemctl is-active $u.service) $(systemd-analyze security --no-pager $u.service | tail -1 | grep -oE '[0-9]+\.[0-9]'); done`, "")
	r.add("network-facing services sandboxed", err == nil && sandboxedOK(sandboxed), oneLine(sandboxed)+errText(err))
	// Virtual machines are GNOME Boxes from Flathub, with its own QEMU: the session reaches KVM.
	kvm, _ := g.run(`if [ -e /dev/kvm ]; then stat -c %a /dev/kvm; else echo none; fi`, "")
	if strings.TrimSpace(kvm) == "none" {
		r.skip("KVM for the session", "this VM has no nested KVM")
	} else {
		r.add("KVM for the session", strings.TrimSpace(kvm) == "666", "/dev/kvm "+oneLine(kvm))
	}
	// A finger is a complement to the password, never in its place: fprintd starts when the bus is
	// asked for it, and only GDM's own fingerprint service - run beside the password at the login
	// and lock screens - takes one; sudo, polkit and the password's service do not.
	finger, err := g.run(`busctl --system list --activatable --no-legend | awk '$1=="net.reactivated.Fprint"{print $1}'; `+
		`grep -l pam_fprintd /etc/pam.d/* | sort | tr '\n' ' '`, "")
	r.add("fingerprint beside the password", err == nil &&
		strings.Join(strings.Fields(finger), " ") == "net.reactivated.Fprint /etc/pam.d/gdm-fingerprint", oneLine(finger)+errText(err))
	// The booted root's setuid and setgid programs are bake's (cmd/image/setuid.go), and polkit
	// asks in the service its socket starts.
	suid, err := g.run(`find / -xdev -type f -perm /6000 | sort | tr '\n' ' '; systemctl is-enabled polkit-agent-helper.socket`, "")
	r.add("setuid programs", err == nil && strings.Join(strings.Fields(suid), " ") == setuidOnRoot()+" enabled", oneLine(suid)+errText(err))
	// The Wolfi container its entry in the app grid enters: made on Docker, apk inside it, and the
	// cloud CLIs distrobox.conf installs into it.
	box, err := g.run(`cd /tmp && `+asLive+`timeout 900 distrobox create --yes >/dev/null 2>&1 && `+asLive+`timeout 600 distrobox enter wolfi -- sh -c 'apk --version; aws --version; gcloud --version | head -1; test -s /usr/share/terminfo/x/xterm-ghostty && echo ghostty-terminfo' 2>&1 | tail -4`, "")
	r.add("wolfi container", err == nil && strings.Contains(box, "apk-tools") && strings.Contains(box, "aws-cli/2.") && strings.Contains(box, "Google Cloud SDK") && strings.Contains(box, "ghostty-terminfo"), oneLine(box)+errText(err))
	// Ghostty's TERM, which ncurses programs (top, nano, htop) refuse to start without, and the
	// entry its ssh-terminfo feature sends a server with infocmp.
	colors, err := g.run(`TERM=xterm-ghostty tput colors && infocmp -0 -x xterm-ghostty | grep -c '^xterm-ghostty|'`, "")
	r.add("ghostty's terminfo", err == nil && strings.Join(strings.Fields(colors), " ") == "256 1", oneLine(colors)+errText(err))
	// Task is the recipe's, which the lock pins, and not Wolfi's older one.
	task := "the lock's task"
	if l, err := lock.Read("image/apko.lock.yaml"); err == nil {
		task, _, _ = strings.Cut(l.Pinned()["task"], "-r")
	}
	tools, err := g.run(`task --version && ifconfig lo | head -1 && unpigz --version 2>&1 | head -1`, "")
	r.add("command-line tools", err == nil && task != "" && strings.HasPrefix(tools, task+"\n") && strings.Contains(tools, "lo:"), oneLine(tools)+errText(err))
	// Their manuals (the -doc packages), and the index bake made in /usr (etc/man_db.conf), which
	// whatis reads.
	manual, err := g.run(`man -w top && whatis ls`, "")
	r.add("manuals", err == nil && strings.Contains(manual, "/usr/share/man/man1/top.1") && strings.Contains(manual, "ls (1)"), oneLine(manual)+errText(err))
	// ~/.local/bin on the PATH, last: the session's (usr/lib/environment.d), and a login shell's,
	// whose PATH starts anew (etc/profile.d/construct-local-bin.sh): login's own PATH and --login,
	// as sshd and login start one. runuser -l does not stand in: bash reads /etc/profile for a
	// login shell given a command only with --login.
	path, err := g.run(asLive+`systemctl --user show-environment | grep '^PATH='; runuser -u live -- env -i HOME=/var/home/live PATH=/usr/local/bin:/bin:/usr/bin bash --login -c 'echo "PATH=$PATH"'`, "")
	r.add("~/.local/bin last on the PATH", err == nil && strings.Count(path, ":/var/home/live/.local/bin\n") == 2, oneLine(path)+errText(err))
	// The default terminal's shell reads ~/.bashrc, where a person puts their PATH: Ghostty starts
	// bash --posix with its integration in ENV, which has to source ~/.bashrc itself. The line
	// answers once and closes its window, so the app checks open Ghostty as before.
	rc, err := g.run(`f=/var/home/live/.bashrc; cp -a "$f" /tmp/bashrc.saved 2>/dev/null; rm -f /tmp/bashrc-read; `+
		`echo 'if [ -e /tmp/bashrc-once ]; then rm -f /tmp/bashrc-once; echo "$0 $-" > /tmp/bashrc-read; exit; fi' >> "$f" && chown live: "$f" && touch /tmp/bashrc-once && chmod 666 /tmp/bashrc-once`, "")
	if err == nil {
		_, err = g.eval(`Shell.AppSystem.get_default().lookup_app("com.mitchellh.ghostty.desktop").open_new_window(-1)`)
	}
	if err == nil {
		until(20*time.Second, time.Second, func() bool {
			out, _ := g.run(`cat /tmp/bashrc-read 2>/dev/null`, "")
			return strings.TrimSpace(out) != ""
		})
		rc, err = g.run(`cat /tmp/bashrc-read; rm -f /tmp/bashrc-once; f=/var/home/live/.bashrc; if [ -e /tmp/bashrc.saved ]; then mv /tmp/bashrc.saved "$f"; else rm -f "$f"; fi`, "")
	}
	// $0 and $-: bash, interactive.
	sh := strings.Fields(rc)
	r.add("ghostty's shell reads ~/.bashrc", err == nil && len(sh) == 2 && strings.HasSuffix(sh[0], "bash") && strings.Contains(sh[1], "i"), oneLine(rc)+errText(err))
	// And ssh's, a login shell, which reads ~/.bash_profile, ~/.bash_login or ~/.profile instead:
	// a home with none of them sources ~/.bashrc (etc/profile.d/construct-bashrc.sh). bash -i -l
	// with a fresh environment, as sshd starts one.
	login, err := g.run(`f=/var/home/live/.bashrc; cp -a "$f" /tmp/bashrc.saved 2>/dev/null; echo 'CONSTRUCT_RC=read' >> "$f" && chown live: "$f" && `+
		`runuser -u live -- env -i HOME=/var/home/live PATH=/usr/bin:/bin bash -i -l -c 'echo "rc=$CONSTRUCT_RC"' 2>/dev/null; `+
		`if [ -e /tmp/bashrc.saved ]; then mv /tmp/bashrc.saved "$f"; else rm -f "$f"; fi`, "")
	r.add("a login shell reads ~/.bashrc", err == nil && strings.Contains(login, "rc=read"), oneLine(login)+errText(err))
	// Flathub is a static remote (usr/share/flatpak/remotes.d), added the first time flatpak
	// looks; Chrome is installed as a person does, when asked for.
	chrome, err := g.run(`timeout 900 flatpak install --system --noninteractive -y flathub com.google.Chrome >/dev/null 2>&1 && flatpak info --system com.google.Chrome | grep -m1 Ref:`, "")
	r.add("flathub", err == nil && strings.Contains(chrome, "com.google.Chrome"), oneLine(chrome)+errText(err))
	// libadwaita apps, the image's and Flathub's, take Orchis from ~/.config/gtk-4.0: real files
	// (construct theme), which a Flatpak reads through the image's read-only override. The marker
	// is the dark styles' media query, which only the Orchis fork's light gtk.css carries.
	gtk4, err := g.run(`f=/var/home/live/.config/gtk-4.0/gtk.css; test -f "$f" && ! test -L "$f" && `+asLive+`flatpak run --command=sh com.google.Chrome -c 'grep -c "prefers-color-scheme" "$HOME/.config/gtk-4.0/gtk.css"' 2>&1`, "")
	r.add("gtk4 theme in flatpak", err == nil && strings.TrimSpace(lastLine(gtk4)) != "0", "Chrome's sandbox reads the copied gtk.css: "+lastLine(gtk4))
	// GTK 3 apps from Flathub - Chrome's own window - find the theme gtk-theme names in ~/.themes,
	// which construct theme fills and the same override shows them.
	gtk3, err := g.run(`t=$(`+asLive+`gsettings get org.gnome.desktop.interface gtk-theme | tr -d "'"); `+asLive+`flatpak run --command=sh com.google.Chrome -c "test -s \"\$HOME/.themes/$t/gtk-3.0/gtk.css\" && echo \"$t\"" 2>&1`, "")
	r.add("gtk3 theme in flatpak", err == nil && strings.HasPrefix(strings.TrimSpace(lastLine(gtk3)), "Orchis-Construct-"), "Chrome's sandbox finds gtk-theme in ~/.themes: "+lastLine(gtk3))
	// The brand's wallpaper, light and dark: both files the session's background names are there.
	wall, err := g.run(`for k in picture-uri picture-uri-dark; do u=$(`+asLive+`gsettings get org.gnome.desktop.background $k | tr -d "'"); f=${u#file://}; test -s "$f" && echo "$f"; done`, "")
	r.add("the brand's wallpaper", err == nil && strings.Count(wall, "/usr/share/backgrounds/construct/") == 2, oneLine(wall)+errText(err))
}

// appView is an app's first window as a view: what its screenshot validates, by the app.
func appView(id string) viewMeta {
	name := strings.TrimSuffix(id, ".desktop")
	m := viewMeta{name, needle.GroupApp,
		"The first window " + name + " opens, a few seconds in: a dark window on f with its ring, the headerbar and views on g, at most one solid primary",
		[]string{"S3", "C3", "T2"}}
	switch id {
	case "com.mitchellh.ghostty.desktop":
		m.about, m.rules = "Ghostty's first window: its headerbar and terminal on g, Construct Dark from the palette, never its own grey", []string{"X1", "S3"}
	case "code.desktop":
		m.about, m.rules = "VS Code as it first opens, its onboarding over the workbench", []string{"X1"}
	case "com.google.Chrome.desktop":
		m.about, m.rules = "Chrome's first window in GTK mode: its tab strip from the theme, not Chrome's own dark grey", []string{"X3"}
	case "firefox.desktop":
		m.about, m.rules = "Firefox's first window under Orchis-Construct", []string{"X3"}
	case "org.gnome.Software.desktop":
		m.about = "Software's Installed page, what the image carries: its front page is Flathub's of the day"
	}
	return m
}

func (g *guest) runApp(a app) (bool, string) {
	v, err := g.eval(fmt.Sprintf(`const a = Shell.AppSystem.get_default().lookup_app(%q); a ? (a.activate(), "launched") : "missing"`, a.id))
	if err != nil {
		return false, err.Error()
	}
	if v != `"launched"` {
		return false, "not installed (no desktop file)"
	}
	if !until(a.timeout, time.Second, func() bool { return g.windows(a.id) > 0 }) {
		return false, fmt.Sprintf("no window within %v", a.timeout)
	}
	var title string
	_ = g.evalJSON(fmt.Sprintf(`return lfAppWindow(%q)?.get_title() ?? "";`, a.id), &title)
	return true, fmt.Sprintf("window %q", title)
}

func (g *guest) runPanel(p string) (bool, string) {
	if _, err := g.eval(fmt.Sprintf(`GLib.spawn_command_line_async("gnome-control-center %s")`, p)); err != nil {
		return false, err.Error()
	}
	if !until(20*time.Second, time.Second, func() bool { return g.windows(settingsApp) > 0 }) {
		return false, "Settings opened no window"
	}
	time.Sleep(3 * time.Second) // the panel fills in after the window maps
	return true, "opened"
}

// extension is one GNOME Shell extension the session enables, as the shell's extension manager
// sees it.
type extension struct {
	uuid, err string
	state     int // ExtensionState: 1 active, 3 error, 4 out of date (misc/extensionUtils.js)
	found     bool
}

func (e extension) ok() bool { return e.found && e.state == 1 }

func (e extension) detail() string {
	switch {
	case !e.found:
		return "enabled, but the shell does not know it: not installed"
	case e.state == 1:
		return "active"
	case e.state == 4:
		return "out of date: its metadata.json does not list this shell's version"
	default:
		return fmt.Sprintf("state %d: %s", e.state, e.err)
	}
}

// extensions are the extensions the test user's session enables (org.gnome.shell
// enabled-extensions, which the image's dconf defaults set), each with the state the running shell
// gives it: an extension that broke with this shell, or is not there, fails the test.
func (g *guest) extensions() []extension {
	list, err := g.run(asLive+`gsettings get org.gnome.shell enabled-extensions`, "")
	if err != nil {
		return []extension{{uuid: "(enabled-extensions)", err: err.Error()}}
	}
	var enabled []string
	for _, f := range strings.FieldsFunc(list, func(r rune) bool { return r == '[' || r == ']' || r == ',' || r == ' ' || r == '\n' }) {
		if f = strings.Trim(f, `'"`); f != "" && f != "@as" {
			enabled = append(enabled, f)
		}
	}
	var rows [][]any
	if err := g.evalJSON(`return Main.extensionManager.getUuids().map(u => { const e = Main.extensionManager.lookup(u); return [u, e.state, e.error ? String(e.error) : ""]; });`, &rows); err != nil {
		return []extension{{uuid: "(extension manager)", err: err.Error()}}
	}
	known := map[string]extension{}
	for _, row := range rows {
		if len(row) != 3 {
			continue
		}
		uuid, _ := row[0].(string)
		state, _ := row[1].(float64)
		msg, _ := row[2].(string)
		known[uuid] = extension{uuid: uuid, state: int(state), err: msg, found: true}
	}
	out := make([]extension, 0, len(enabled))
	for _, u := range enabled {
		if e, ok := known[u]; ok {
			out = append(out, e)
		} else {
			out = append(out, extension{uuid: u})
		}
	}
	return out
}

// notifications fails a login that greets the user with a notification: a fresh account on a
// fresh image has nothing to be told, so one there is a component announcing itself (Dash to
// Panel's "has been updated" did, on every first login).
func (g *guest) notifications() (bool, string) {
	var titles []string
	if err := g.evalJSON(`return Main.messageTray.getSources().flatMap(s => s.notifications.map(n => s.title + ": " + n.title));`, &titles); err != nil {
		return false, err.Error()
	}
	if len(titles) > 0 {
		return false, strings.Join(titles, "; ")
	}
	return true, "none at login"
}

// shellView is a part of the shell drawn only by the shell theme: a screenshot of each is how a
// theme written for an older shell shows what it does not style. wake is input sent before the
// screenshot: a locked session turns its display off at once, and only input brings it back.
// settle is how long the view takes to be what is shot, when not shellSettle. about and rules are
// what the view validates, for its needle; measure is its lf checks, none when it has only the
// sweep every view has.
type shellView struct {
	name, open, close string
	wake              func(v *qemu.VM, l *lf)
	settle            time.Duration
	about             string
	rules             []string
	measure           func(l *lf, name string, img image.Image)
}

// waitSearch waits for the overview's search to have its results: until the providers have
// answered the section is a spinner and "Searching", which a slow machine still shows when the
// settle time is up.
func waitSearch(_ *qemu.VM, l *lf) {
	l.g.shellUntil(20*time.Second, `Main.overview.searchController._searchResults.searchInProgress === false`)
}

// wakePointer moves the pointer, which brings a locked session's display back.
func wakePointer(v *qemu.VM, _ *lf) {
	_ = v.PointTo(16000, 16000)
	_ = v.PointTo(16400, 16400)
	time.Sleep(2 * time.Second)
}

// wakeKey wakes the display with a first key; the second lifts the curtain to the prompt, and a
// modifier alone does not.
func wakeKey(v *qemu.VM, _ *lf) {
	_ = v.Key("shift")
	time.Sleep(2 * time.Second)
	_ = v.Key("spc")
	time.Sleep(2 * time.Second)
}

// wakePassword types a wrong password into the prompt. PAM takes its time to refuse: the message
// comes after its delay. GDM shows it for a while and then clears it, so the prompt is measured
// first, before the screenshot, and judged with the view.
func wakePassword(v *qemu.VM, l *lf) {
	_ = v.TypeText("wrong")
	time.Sleep(4 * time.Second)
	l.measureLockError()
}

// shellSettle is how long a view is given: menus open in under a second; a window (Settings)
// needs a few to draw.
const shellSettle = 4 * time.Second

// shellViews ends with the lock screen: its prompt is the unlock dialog the shell's AuthPrompt
// draws, which GNOME 51 restyled, and nothing after it in the run must find the session locked.
var shellViews = []shellView{
	{"overview", `Main.overview.show()`, `Main.overview.hide()`, nil, 0,
		"The overview on the boot's black, the workspace card the wallpaper drawn small, its mark where the wallpaper puts it",
		[]string{"S4", "W1"}, (*lf).viewOverview},
	// The one shell view in the light scheme: the shell is dark in both, and what light changes in
	// the overview is the wallpaper its workspace card draws small.
	{"overview-light",
		`new Gio.Settings({schema_id: "org.gnome.desktop.interface"}).set_string("color-scheme", "default"); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 1500, () => { Main.overview.show(); return GLib.SOURCE_REMOVE; })`,
		`Main.overview.hide(); new Gio.Settings({schema_id: "org.gnome.desktop.interface"}).set_string("color-scheme", "prefer-dark")`, nil, 6 * time.Second,
		"The overview in the light scheme: the shell's ground still the boot's black, the workspace card the light wallpaper drawn small",
		[]string{"S4", "W3"}, (*lf).viewOverviewLight},
	{"overview-search", `Main.overview.show(); Main.overview.searchEntry.set_text("se")`, `Main.overview.searchEntry.set_text(""); Main.overview.hide()`, waitSearch, 0,
		"The overview's search: the entry and the results' section on h with the ring, the section's radius concentric with its controls'",
		[]string{"S2", "R1"}, (*lf).viewSearch},
	{"app-grid", `Main.overview.showApps()`, `Main.overview.hide()`, nil, 0,
		"The app grid on the boot's black, every app's icon Tela's or a brand tile",
		[]string{"S4", "X2"}, (*lf).viewAppGrid},
	// A folder of the app grid open, as a click opens it: its dialog grows from the folder's icon to
	// the apps it holds. On a laptop it stopped at the name's row, the apps under it unseen.
	{"app-folder",
		`Main.overview.showApps(); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 1500, () => { lfAll(Main.overview._overview, lfClass('app-folder')).find(f => f.is_mapped() && f.reactive)?.emit('clicked', 1); return GLib.SOURCE_REMOVE; })`,
		`Main.overview.hide()`, nil, 5 * time.Second,
		"A folder of the app grid open: its dialog on g with the ring and its radius, its name at the top, the apps it holds in a grid under it",
		[]string{"S3", "E3"}, nil},
	{"quick-settings", `Main.panel.statusArea.quickSettings.menu.open()`, `Main.panel.statusArea.quickSettings.menu.close()`, nil, 0,
		"Quick settings: the menu on h with its ring and concentric radius, toggles on as the on tint with the accent's 24 px disc and text, off in text",
		[]string{"S2", "C3", "C4", "R1"}, (*lf).viewQuickSettings},
	// The first quick toggle on screen with the key focus, once the menu is open: its focus ring,
	// against the view above. Hidden toggles (no Bluetooth, no Wi-Fi) come first in the tree.
	{"quick-settings-focus",
		`const m = Main.panel.statusArea.quickSettings.menu; m.open(); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 800, () => { lfAll(m.box, lfClass('quick-toggle')).find(t => t.is_mapped() && t.reactive)?.grab_key_focus(); return GLib.SOURCE_REMOVE; })`,
		`Main.panel.statusArea.quickSettings.menu.close()`, nil, 0,
		"A quick toggle with the key focus: the accent's inset 2 px ring, and nothing else on the screen changed",
		[]string{"F1", "C8"}, (*lf).viewQuickFocus},
	// A toggle's menu expanded (the network's): a well in the menu, not a light slab.
	{"quick-settings-submenu",
		`const m = Main.panel.statusArea.quickSettings.menu; m.open(); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 800, () => { lfAll(m.box, lfClass('quick-toggle-has-menu')).find(t => t.is_mapped() && t.menuEnabled)?.menu.open(true); return GLib.SOURCE_REMOVE; })`,
		`const m = Main.panel.statusArea.quickSettings.menu; lfAll(m.box, lfClass('quick-toggle-has-menu')).forEach(t => t.menu?.close(false)); m.close()`, nil, 0,
		"A quick toggle's menu expanded: a well of g inside the menu, not a light slab",
		[]string{"S2", "E3"}, (*lf).viewSubmenu},
	// A quick toggle in each step of its states, forced with St's pseudo-classes since no pointer
	// holds three toggles at once: on at rest, under the pointer, pressed. Only the classes it
	// added are taken off again: a toggle that is on keeps its own.
	{"states",
		`const m = Main.panel.statusArea.quickSettings.menu; m.open(); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 800, () => { lfAll(m.box, lfClass('quick-toggle')).filter(t => t.is_mapped() && t.reactive).slice(0, 3).forEach((t, i) => { t._lfAdded = [['checked'], ['checked', 'hover'], ['checked', 'active']][i].filter(c => !t.has_style_pseudo_class(c)); t._lfAdded.forEach(c => t.add_style_pseudo_class(c)); t._lfState = ['rest', 'hover', 'active'][i]; }); return GLib.SOURCE_REMOVE; })`,
		`const m = Main.panel.statusArea.quickSettings.menu; lfAll(m.box, t => t._lfState !== undefined).forEach(t => { t._lfAdded.forEach(c => t.remove_style_pseudo_class(c)); delete t._lfAdded; delete t._lfState; }); m.close()`, nil, 0,
		"Quick toggles on at rest, under the pointer and pressed: the on tint at rest, its hover step under the pointer and pressed, the label text on all three",
		[]string{"S2", "C3"}, (*lf).viewStates},
	{"calendar", `Main.panel.statusArea.dateMenu.menu.open()`, `Main.panel.statusArea.dateMenu.menu.close()`, nil, 0,
		"The date menu: the calendar on h at the quick settings' height, today on (the on tint, text at 700) with no ring, the month's days in text, the other months' muted",
		[]string{"S2", "F1", "C2", "R1"}, (*lf).viewCalendar},
	// A day that is not today with the key focus: the ring is focus's alone (F1).
	{"calendar-focus",
		`const m = Main.panel.statusArea.dateMenu; m.menu.open(); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 800, () => { (m._calendar._buttons ?? []).find(b => b.is_mapped() && b.reactive && !b.has_style_class_name('calendar-today') && !b.has_style_class_name('calendar-other-month'))?.grab_key_focus(); return GLib.SOURCE_REMOVE; })`,
		`Main.panel.statusArea.dateMenu.menu.close()`, nil, 0,
		"A day that is not today with the key focus: the accent's inset ring is focus's alone",
		[]string{"F1", "C8"}, (*lf).viewDayFocus},
	// The message list dense with notifications, once their banners have gone.
	{"notifications",
		`[["Backup finished", "312 files were copied to the external disk; the oldest copy was removed to make room."], ["Software updates", "A new version of Construct is ready: restart to use it."], ["Disk almost full", "Only 2.1 GB is left on /var. Empty the trash or remove what you no longer need."], ["Connected", "Wired connection established."]].forEach(([t, b]) => Main.notify(t, b)); GLib.timeout_add(GLib.PRIORITY_DEFAULT, 7000, () => { Main.panel.statusArea.dateMenu.menu.open(); return GLib.SOURCE_REMOVE; })`,
		`Main.panel.statusArea.dateMenu.menu.close(); Main.messageTray.getSources().forEach(s => s.destroy())`, nil, 10 * time.Second,
		"The message list dense with notifications: each on h with its ring, its title, body and time readable",
		[]string{"S2", "C2"}, nil},
	// libadwaita apps must follow the light/dark switch: Settings, opened in the light scheme.
	// Opened on Network, at the sidebar's top: Settings reopens on the panel it last showed, and
	// after the panel loop's System the selected row was scrolled out of sight.
	{"settings-light",
		`new imports.gi.Gio.Settings({schema_id: "org.gnome.desktop.interface"}).set_string("color-scheme", "default"); imports.gi.GLib.spawn_command_line_async("gnome-control-center network")`,
		`Shell.AppSystem.get_default().lookup_app("org.gnome.Settings.desktop").request_quit(); new imports.gi.Gio.Settings({schema_id: "org.gnome.desktop.interface"}).set_string("color-scheme", "prefer-dark")`, nil, 0,
		"Settings in the light scheme, the shell still dark: the window on the desk with its ring line, the sidebar the shelf, the selected row the sheet, one headerbar rule across both panes, no bright accent",
		[]string{"S5", "S6", "C11", "E3", "C2"}, (*lf).viewSettingsLight},
	// Shot 2 s after the pointer wakes it: the shell's hint ("Click or press a key") comes after 4 s
	// without input, and a few seconds later the locked screen turns off - a view that waited for
	// the hint was the display switched off.
	{"lock-screen", `Main.screenShield.lock(false)`, ``, wakePointer, 0,
		"The lock screen on the boot's black, its clock regular, nothing of an extension in the panel",
		[]string{"S4", "T2"}, (*lf).viewLock},
	{"lock-prompt", `Main.screenShield.showDialog()`, ``, wakeKey, 0,
		"The unlock prompt the shell's AuthPrompt draws: the entry, and the dialog's default its one primary action",
		[]string{"S2", "C3"}, nil},
	// A wrong password typed into the prompt: its error state.
	{"lock-error", ``, `Main.screenShield.deactivate(false)`, wakePassword, 0,
		"The unlock prompt after a wrong password: it says so, readable on its surface",
		[]string{"S2", "C2"}, (*lf).viewLockError},
}

// Each view opens and closes with lf.go's helpers at hand (find, lfAll), and its lf checks measure
// it while it is open.
func (r *report) shellViews(v *qemu.VM, g *guest, l *lf) {
	for _, s := range shellViews {
		_, err := g.eval(lfPrelude + s.open + "; true")
		r.add("view:"+s.name, err == nil, "screenshot shell-"+s.name+".png")
		settle := s.settle
		if settle == 0 {
			settle = shellSettle
		}
		time.Sleep(settle)
		if s.wake != nil {
			s.wake(v, l)
		}
		l.shot(viewMeta{"shell-" + s.name, needle.GroupShell, s.about, s.rules}, s.measure)
		if s.name == "lock-screen" {
			r.locked(g)
		}
		if s.close != "" {
			_, _ = g.eval(lfPrelude + s.close + "; true")
			g.shellUntil(time.Second, `!Main.overview.animationInProgress`)
		}
	}
}

// asUser runs a command as user, uid, in their session: their home, runtime directory and session
// bus, as their user manager has them.
func asUser(user string, uid int) string {
	return fmt.Sprintf("sudo -u %s env HOME=/var/home/%s XDG_RUNTIME_DIR=/run/user/%d DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus ", user, user, uid, uid)
}

// asLive runs a command in the live user's session.
var asLive = asUser(account.Live.Name, account.Live.UID)

// liveRuntime is the live user's runtime directory, where image/test's probes write.
var liveRuntime = "/run/user/" + strconv.Itoa(account.Live.UID)

// plainDesktop is desktop-plain's ground: a neutral grey, no colour of the palette's.
const plainDesktop = "#808080"

// desktopViews are the desktop over each of the brand's wallpapers and over a flat colour (E2: the
// bars' edge over every one), the desktop at 150%, and Settings in Spanish, whose strings run longer than English's.
// Its fixed sleeps are the needles' settles: the shell loads a wallpaper and fades it in, and lays
// itself out again at a scale, and says nothing when that is drawn.
func (r *report) desktopViews(v *qemu.VM, g *guest, l *lf, sc screen) {
	walls, err := g.run(`ls /usr/share/backgrounds/construct/*.png`, "")
	if err != nil || strings.TrimSpace(walls) == "" {
		r.add("view:desktop wallpapers", false, "no wallpaper in /usr/share/backgrounds/construct"+errText(err))
	}
	for _, f := range strings.Fields(walls) {
		wall := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "construct-"), ".png")
		// The default dark wallpaper is the one the desktop view is shot over: a view of it again
		// differed from desktop by 0.165%, under the tolerance.
		if wall == "dark" {
			continue
		}
		name := "desktop-" + wall
		// Both keys, so the scheme in force shows it.
		_, err := g.run(asLive+`gsettings set org.gnome.desktop.background picture-uri 'file://`+f+`' && `+
			asLive+`gsettings set org.gnome.desktop.background picture-uri-dark 'file://`+f+`'`, "")
		r.add("view:"+name, err == nil, f+errText(err))
		time.Sleep(3 * time.Second)
		about := fmt.Sprintf("Both bars over the %s wallpaper (%s): their edge shows over it", wall, filepath.Base(f))
		if strings.HasSuffix(wall, "light") {
			about += "; a light wallpaper under the shell, which is dark in both schemes"
		}
		l.shot(viewMeta{name, needle.GroupDesktop, about, []string{"E2", "S1"}}, (*lf).viewDesktopGround)
	}
	// No wallpaper at all: a flat colour, as a person who picks one has. Mid grey is neither the
	// brand's ink nor its light desk, so the bars' edge is held over a ground the wallpapers never
	// gave it.
	_, err = g.run(asLive+`gsettings set org.gnome.desktop.background picture-options none && `+
		asLive+`gsettings set org.gnome.desktop.background color-shading-type solid && `+
		asLive+`gsettings set org.gnome.desktop.background primary-color '`+plainDesktop+`'`, "")
	r.add("view:desktop-plain", err == nil, plainDesktop+errText(err))
	time.Sleep(3 * time.Second)
	l.shot(viewMeta{"desktop-plain", needle.GroupDesktop,
		"Both bars over no wallpaper, a flat mid grey: their edge shows without the brand's ground under it",
		[]string{"E2", "S1"}}, (*lf).viewDesktopGround)
	for _, k := range []string{"picture-uri", "picture-uri-dark", "picture-options", "color-shading-type", "primary-color"} {
		_, _ = g.run(asLive+`gsettings reset org.gnome.desktop.background `+k, "")
	}
	time.Sleep(2 * time.Second)

	// 150%: mutter's native backend lays monitors out logically, so fractional scales are offered
	// without its experimental key; gdctl takes the supported scale nearest 1.5. Temporary: it is
	// not written to monitors.xml, and the run sets its own scale back.
	out, err := g.setSessionScale(1.5, 0, 0)
	if err != nil {
		r.skip("view:"+lfScaledDesktop, "gdctl could not set 150%: "+oneLine(lastLines(out, 12))+errText(err))
	} else {
		time.Sleep(4 * time.Second)
		r.add("view:"+lfScaledDesktop, true, "Scale: 1.5")
		// At 150% St's extents are not the screenshot's pixels: its needle is its check.
		l.shot(viewMeta{lfScaledDesktop, needle.GroupDesktop,
			"The desktop at 150%, a fractional scale: the bars, their ring and their text drawn on physical pixels a stage pixel does not divide",
			[]string{"S1", "SP2"}}, nil)
		w, h := sc.logical()
		_, err := g.setSessionScale(float64(sc.Scale), w, h)
		r.add("view:"+lfScaledDesktop+" restored", err == nil, fmt.Sprintf("scale %d again%s", sc.Scale, errText(err)))
		time.Sleep(3 * time.Second)
	}

	// Settings in Spanish: a process of its own, started with the language, once no instance is
	// left for the request to go to.
	g.quitApp(settingsApp)
	until(10*time.Second, time.Second, func() bool { return g.windows(settingsApp) == 0 })
	if _, err := g.eval(`GLib.spawn_command_line_async("env LANGUAGE=es LANG=es_ES.UTF-8 LC_ALL=es_ES.UTF-8 gnome-control-center power")`); err != nil {
		r.add("view:panel-power-es", false, err.Error())
		return
	}
	var title string
	until(20*time.Second, time.Second, func() bool {
		_ = g.evalJSON(`return lfAppWindow("org.gnome.Settings.desktop")?.get_title() ?? "";`, &title)
		return title != ""
	})
	time.Sleep(3 * time.Second) // the panel fills in after the window maps
	r.add("view:panel-power-es", title != "", "window "+title)
	l.shot(viewMeta{"panel-power-es", needle.GroupSettings,
		"Settings' Power panel in Spanish, whose strings run longer than English's: rows and groups that still fit",
		[]string{"S3", "TY4", "TY5"}}, nil)
	g.quitApp(settingsApp)
	// Its windows are gone; the last one's close is animated, and nothing says when it was drawn.
	time.Sleep(2 * time.Second)
}

// unlockLeaves checks that a lock, its prompt and the unlock leave nothing open in the session's
// GDM worker, the process that serves every reauthentication of the session: each once kept its
// D-Bus server and connection (recipes/gdm's patch), 5 files a time, until at the 1024th the lock
// screen could show no prompt again, for no password, finger or key, until a reboot. Three more
// cycles after the lock-screen views, and the count may not grow. Each cycle also drops the
// prompt's channel while its password conversation runs, as a wake from suspend does, and opens
// another: the dropped one's session once lived on through that conversation, a gdm-password
// worker and 4 files a time (recipes/gdm's reauthentication-close-session.patch).
func (r *report) unlockLeaves(v *qemu.VM, g *guest) {
	files := func() int {
		out, _ := g.run(`for p in $(pgrep -x gdm-session-wor); do grep -q gdm-autologin /proc/$p/cmdline && ls /proc/$p/fd | wc -l; done | head -1`, "")
		n, _ := strconv.Atoi(strings.TrimSpace(out))
		return n
	}
	before := files()
	// Each step is given a fixed time: GDM's worker takes it, opening a channel, asking for the
	// password, closing, and the shell sees none of that.
	for range 3 {
		_, _ = g.eval(`Main.screenShield.lock(false); true`)
		time.Sleep(2 * time.Second)
		// showDialog alone shows the clock: the prompt, and its reauthentication, come with
		// _showPrompt, as a key pressed on the lock screen does.
		_, _ = g.eval(`Main.screenShield.showDialog(); Main.screenShield._dialog._showPrompt(); true`)
		time.Sleep(3 * time.Second)
		_, _ = g.eval(`Main.screenShield._dialog._authPrompt._userVerifier._userVerifier.get_connection().close_sync(null); true`)
		time.Sleep(2 * time.Second)
		_, _ = g.eval(`Main.screenShield._dialog._authPrompt.reset(); true`)
		time.Sleep(3 * time.Second)
		_, _ = g.eval(`Main.screenShield.deactivate(false); true`)
		time.Sleep(2 * time.Second)
	}
	// The lock turned the display off, and an unlock asked for by the shell does not turn it on:
	// the views after would be black.
	wakePointer(v, nil)
	// The last cycle's teardown may still be closing when a slow machine is counted at once -
	// Software refreshing Flathub behind the harness made two files show for a while - where a
	// leak never comes back down: the count is given time to settle, not a fixed moment.
	after := files()
	until(20*time.Second, time.Second, func() bool {
		after = files()
		return after <= before
	})
	r.add("unlock leaves nothing open", before > 0 && after <= before,
		fmt.Sprintf("the session's gdm-session-worker: %d files open, %d after three locks, prompts, dropped channels and unlocks", before, after))
}

// deadKeys types accents as a Latin American keyboard does, a dead key and then its letter, into
// the overview's search, and has the shell collect its garbage. Each accent passes through IBus
// as a preedit with an underline: ibus 1.5.34 handed gjs that attribute list as a floating
// reference the text also held, and a collection freed it under the text, killing the session
// (ibus#2889, recipes/ibus). The composed letters say the keys went through IBus at all.
func (r *report) deadKeys(v *qemu.VM, g *guest) {
	const sources = "org.gnome.desktop.input-sources sources"
	const n = 20
	shell := func() string {
		out, _ := g.run(`pgrep -u live -x gnome-shell`, "")
		return strings.TrimSpace(out)
	}
	before := shell()
	saved, err := g.run(asLive+"gsettings get "+sources, "")
	if err == nil {
		_, err = g.run(asLive+`gsettings set `+sources+` "[('xkb', 'latam')]"`, "")
	}
	// The shell takes the source at once, and its keymap reaches mutter after: nothing says when.
	time.Sleep(3 * time.Second)
	if err == nil {
		_, err = g.eval(`Main.overview.show(); true`)
		g.shellUntil(2*time.Second, overviewShown)
	}
	if err == nil {
		_, err = g.eval(`global.stage.set_key_focus(Main.overview.searchEntry); true`)
	}
	// latam's <AD11>, QEMU's bracket_left, is dead_acute.
	for i := 0; i < n && err == nil; i++ {
		if err = v.Key("bracket_left"); err == nil {
			err = v.Key("a")
		}
	}
	composed := fmt.Sprintf(`Main.overview.searchEntry.get_text() === 'á'.repeat(%d)`, n)
	typed := ""
	if err == nil {
		g.shellUntil(time.Second, composed)
		typed, err = g.eval(composed)
	}
	_, _ = g.eval(`Main.overview.hide(); true`)
	g.shellUntil(2*time.Second, overviewHidden)
	// The preedits' texts and lists are held by nothing but their wrappers now: each collection
	// frees what it finds dead, and the main loop's turns between them finalize what the last
	// one freed, where a text freed under its list kills the session.
	for range 3 {
		_, _ = g.eval(`imports.system.gc(); true`)
		time.Sleep(time.Second)
	}
	after := shell()
	_, _ = g.run(asLive+`gsettings set `+sources+` "$(cat)"`, strings.TrimSpace(saved))
	r.add("dead keys", err == nil && typed == "true" && before != "" && after == before,
		fmt.Sprintf("%d accents typed on latam into the overview's search: composed %s; gnome-shell %s, after collecting %s", n, typed, before, after)+errText(err))
}

// lockScreenRoles are the panel's own indicators the lock screen shows (gnome-shell's
// js/ui/panel.js PANEL_ITEM_IMPLEMENTATIONS, less what _hideIndicators hides): anything else the
// panel shows while locked is an extension's.
var lockScreenRoles = []string{"activities", "quickSettings", "dateMenu", "a11y", "keyboard", "dwellClick", "screenRecording", "screenSharing"}

// locked checks what the lock screen shows of the extensions. Tiling Shell and AppIndicator stay
// enabled there (session-modes unlock-dialog), so a lock does not tear them down and build them
// again, and each hides what it puts in the panel; nothing of an extension may show on it.
func (r *report) locked(g *guest) {
	var state string
	err := g.evalJSON(`return String(Main.extensionManager.lookup("tilingshell@ferrarodomenico.com")?.state);`, &state)
	// ExtensionState.ACTIVE
	r.add("locked: tilingshell stays enabled", err == nil && state == "1", "state "+state+errText(err))
	roles, _ := json.Marshal(lockScreenRoles)
	var shown []string
	err = g.evalJSON(`return Object.entries(Main.panel.statusArea).filter(([role, i]) => !`+string(roles)+
		`.includes(role) && i.container.visible && i.visible).map(([role]) => role);`, &shown)
	r.add("locked: no extension in the panel", err == nil && len(shown) == 0, fmt.Sprintf("shown: %v", shown)+errText(err))
}

// keyringRoundTrip is a shell command that keeps a secret in user's login keyring and reads it
// back, printing "kept" when both work within a timeout - which a password prompt would outlast.
func keyringRoundTrip(user string, uid int) string {
	env := asUser(user, uid) + "timeout 20 "
	return `echo kept | ` + env + `secret-tool store --label=harness harness probe 2>&1 && ` + env + `secret-tool lookup harness probe 2>&1`
}

// secureBoot checks the machine came up with Secure Boot on, in user mode - the keys systemd-boot
// enrolled from the ESP - and the kernel locked down for it.
func (r *report) secureBoot(g *guest) {
	out, _ := g.run(`bootctl status 2>/dev/null | grep -E 'Secure Boot:'; cat /sys/kernel/security/lockdown`, "")
	r.add("secure boot", strings.Contains(out, "Secure Boot: enabled (user)") && strings.Contains(out, "[integrity]"), oneLine(out))
}

// dbxCurrent checks the stick's dbx (espTree) is the one fwupd finds current. A newer dbx from
// Microsoft fails this at once, rather than as a notification over the views on the runs GNOME
// Software is quick enough: build/dbx.auth moves, to the .bin of LVFS's newest
// com.microsoft.dbx.x64-kek2023.firmware cabinet. It fetches LVFS's metadata itself, because fwupd
// offers nothing without it, whatever the dbx, and the machine's own refresh is an hourly timer with
// an hour's random delay, or GNOME Software when it gets there.
func (r *report) dbxCurrent(g *guest) {
	out, _ := g.run(`test -s /sys/firmware/efi/efivars/dbx-d719b2cb-3d3a-4596-a3bc-dad00e67656f && echo enrolled; `+
		`fwupdmgr refresh --force >/dev/null 2>&1 && echo metadata; `+
		`fwupdmgr get-updates --no-unreported-check --json 2>&1 | grep -c '"UEFI dbx"'`, "")
	r.add("dbx current", strings.Contains(out, "enrolled") && strings.Contains(out, "metadata") && strings.TrimSpace(lastLine(out)) == "0", oneLine(out))
}

// efiPrograms checks the root's EFI programs are the signed ones the firmware runs: systemd-boot on
// the ESP is the root's .signed, which construct-boot-update.service keeps it at, and fwupd's capsule
// loader has its signed copy beside it, which fwupd copies to the ESP with Secure Boot on.
func (r *report) efiPrograms(g *guest) {
	out, _ := g.run(`systemctl is-active construct-boot-update.service; esp=$(bootctl --print-esp-path) && `+
		`cmp $esp/EFI/systemd/systemd-bootx64.efi /usr/lib/systemd/boot/efi/systemd-bootx64.efi.signed && echo boot-signed; `+
		`f=/usr/libexec/fwupd/efi/fwupdx64.efi; test -s $f.signed && ! cmp -s $f $f.signed && echo fwupd-signed`, "")
	r.add("the root's EFI programs, signed", strings.Contains(out, "active") && strings.Contains(out, "boot-signed") && strings.Contains(out, "fwupd-signed"), oneLine(out))
}

// loaderCache checks that the first boot of a new release leaves /etc's link to the loader's cache
// in /usr: without /etc/.updated, as after an update, ConditionNeedsUpdate holds, and ldconfig
// wrote its own cache over the link, onto /var.
func (r *report) loaderCache(g *guest) {
	out, _ := g.run(`rm /etc/.updated && systemctl start ldconfig.service && readlink /etc/ld.so.cache`, "")
	r.add("the loader's cache stays in /usr", strings.TrimSpace(out) == "../usr/lib/ld.so.cache", oneLine(out))
}

// etcCopies checks no file of the image's /etc was copied into /var as it was - /etc is an
// overlay over /var, and a chmod or chown of the image's file copies it up unchanged, where it
// hides every later release's version of it: fwupd's 0640 on its config kept a machine's first
// release's, and the capsule loader's setting never arrived. A file changed in content is a
// person's or a service's own and stays. Checked once the run has started what it starts.
func (r *report) etcCopies(g *guest) {
	out, err := g.run(`set -e; mkdir -p /run/construct-lower; mount --bind / /run/construct-lower; `+
		`cd /var/lib/construct/etc/upper; find . -type f | while read -r f; do l=/run/construct-lower/etc/${f#./}; `+
		`if [ -f "$l" ] && cmp -s "$f" "$l"; then echo "/etc/${f#./}"; fi; done; umount /run/construct-lower`, "")
	r.add("/etc's files stay the image's", err == nil && strings.TrimSpace(out) == "", "copied into /var unchanged: "+oneLine(out)+errText(err))
}

// installerWindows counts the graphical installer's windows on the live session's screen.
const installerWindows = `global.get_window_actors().map(a => a.meta_window).filter(w => w.get_wm_class() === "io.github.construct_linux.Installer")`

// installerWindowCount is how many windows the graphical installer has open: -1 when the shell
// does not answer.
func (g *guest) installerWindowCount() int {
	var n int
	if err := g.evalJSON(`return `+installerWindows+`.length;`, &n); err != nil {
		return -1
	}
	return n
}

// settingsApp is GNOME Settings' application id.
const settingsApp = "org.gnome.Settings.desktop"

// installer checks the live session offers the graphical installer at login on a stick, and
// nowhere else; its window is shot, measured (lf), and closed, so it covers nothing after.
func (r *report) installer(v *qemu.VM, g *guest, l *lf, stick bool) {
	// On a stick the installer autostarts a few seconds after the login; anywhere else, one look.
	wait := map[bool]time.Duration{true: time.Minute, false: 0}[stick]
	var n int
	until(wait, 2*time.Second, func() bool { n = g.installerWindowCount(); return n == 1 })
	want := map[bool]int{true: 1, false: 0}[stick]
	r.add("installer offered", n == want, fmt.Sprintf("%d installer windows on a stick=%v", n, stick))
	// Its pages, walked as a person does (image/test/rootfs/usr/lib/construct-test), and the two a
	// person must read whole - installing, done - as the walk drew them, for the report.
	walked, err := g.run(asLive+`WAYLAND_DISPLAY=wayland-0 /usr/lib/construct-test/walk-installer.py 2>&1`, "")
	r.add("installer's pages", err == nil && strings.Contains(walked, "walked"), lastLine(walked)+errText(err))
	for _, page := range []string{"installer-installing", "installer-done"} {
		r.guestFile(liveRuntime+"/construct-test/"+page+".png", page+".png", g)
	}
	if stick && n == 1 {
		// Centred in the work area as mutter places a window once the bars are there: it maps at
		// login, while they may still be reserving their room, and landed 12 px apart run to run.
		_, _ = g.eval(installerWindows + `.forEach(w => { const a = w.get_work_area_current_monitor(), f = w.get_frame_rect(); ` +
			`w.move_frame(true, a.x + Math.floor((a.width - f.width) / 2), a.y + Math.floor((a.height - f.height) / 2)); }); true`)
		// The window is drawn again where it was moved, and nothing says when it was.
		time.Sleep(2 * time.Second)
		l.shot(viewMeta{"installer", needle.GroupInstaller,
			"The graphical installer as a stick's live session offers it: its body f, its headerbar g with one rule under it, the ring outside it",
			[]string{"S3", "E3", "C3"}}, (*lf).viewInstaller)
		_, _ = g.eval(installerWindows + `.forEach(w => w.delete(global.get_current_time())); true`)
		until(time.Second, 250*time.Millisecond, func() bool { return g.installerWindowCount() == 0 })
	}
}

// suspend sleeps the machine as a laptop's lid does and wakes it: it slept (the kernel counts a
// successful suspend), the session came back locked - /var's key stays in memory while it sleeps,
// and the lock screen is what keeps it - and the network is up again. Last: the session stays
// locked after it.
//
// It sleeps as the laptops Construct is for do: s2idle, modern standby, the one state they have.
// QEMU's S3 is no stand-in for them - its xHCI controller cannot save and restore its state
// (USBSTS SRE), the kernel resets it on resume, and the stick the live root is read from comes
// back offline. A key press wakes it: the PS/2 keyboard is made a wakeup source, as a laptop's is.
func (r *report) suspend(v *qemu.VM, g *guest) {
	before, _ := g.run(`cat /sys/power/suspend_stats/success`, "")
	start, serr := g.uptime()
	_, err := g.run(`echo s2idle > /sys/power/mem_sleep && echo enabled > /sys/devices/platform/i8042/serio0/power/wakeup`, "")
	if err == nil {
		// --no-block: the job ends only once the machine is awake again, which this side does.
		_, err = g.run(`systemctl suspend --no-block`, "")
	}
	// Asleep once the guest stops answering, and slept once the kernel counted it. A guest still
	// paging in what the bench's OOM pushed out stops answering before logind has even frozen the
	// session: the key pressed then wakes nothing, and the sleep that follows waits for another.
	after := before
	for range 3 {
		if err != nil || strings.TrimSpace(after) != strings.TrimSpace(before) {
			break
		}
		if g.waitGone(30 * time.Second) {
			time.Sleep(3 * time.Second)
			err = v.Key("shift")
		}
		if err == nil {
			err = g.wait(2 * time.Minute)
		}
		after, _ = g.run(`cat /sys/power/suspend_stats/success`, "")
	}
	// The logins refused while the sessions were frozen are left out of the journal's errors
	// (withoutFrozenLogins). /proc/uptime counts the sleep and the journal's monotonic clock does
	// not, so the window's end runs late, never early.
	if end, eerr := g.uptime(); serr == nil && eerr == nil {
		r.sleepWindow = [2]float64{start, end}
	}
	// What the machine said from the suspend on: what a resume broke is read here.
	resumed, _ := g.run(`journalctl -b -q --no-pager -o short-monotonic -p warning --since "-5min"`, "")
	r.save("resume.txt", resumed)
	slept := err == nil && strings.TrimSpace(after) != strings.TrimSpace(before)
	if !slept {
		// What logind and the kernel said, for the failure to carry its own reason.
		// The kernel's own account first: a suspend it tried and aborted counts as a failure, with
		// the device and the error that stopped it.
		why, _ := g.run(`cat /sys/power/mem_sleep; cd /sys/power/suspend_stats && echo "fail=$(cat fail) failed_suspend=$(cat failed_suspend) last_failed_dev=$(cat last_failed_dev) last_failed_errno=$(cat last_failed_errno)"; `+
			`journalctl -b -q -o short-monotonic -u systemd-logind -u systemd-suspend.service --since -3min | tail -8; systemd-inhibit --list --no-legend --no-pager | head -5`, "")
		r.add("suspend and resume", false, "suspends: "+oneLine(before)+" -> "+oneLine(after)+errText(err)+"; "+oneLine(why))
		return
	}
	r.add("suspend and resume", true, "suspends: "+oneLine(before)+" -> "+oneLine(after))
	locked, _ := g.eval(`Main.screenShield.locked`)
	r.add("locked after resume", locked == "true", "screenShield.locked: "+locked)
	// construct power's sleep hook wrote what the suspend cost.
	// systemd-sleep runs the post hooks after the machine answers again: waited for.
	var hook string
	until(30*time.Second, time.Second, func() bool {
		hook, _ = g.run(`journalctl -b -q -o cat MESSAGE_ID=8b1d2f6c3a4e4d0f9c7b5a2e1f6d3c4b | tail -1`, "")
		return strings.TrimSpace(hook) != ""
	})
	if !strings.HasPrefix(hook, "Slept ") {
		// The hook's own words, when it said something else.
		hook, _ = g.run(`journalctl -b -q -o cat -t systemd-sleep -t construct-power | tail -4`, "")
		r.add("the suspend is measured", false, oneLine(hook))
	} else {
		r.add("the suspend is measured", true, oneLine(hook))
	}
	var net string
	until(30*time.Second, time.Second, func() bool {
		net, _ = g.run(`nmcli -t -f STATE general`, "")
		return strings.TrimSpace(net) == "connected"
	})
	r.add("network after resume", strings.TrimSpace(net) == "connected", oneLine(net))
}

// bench runs construct bench briefly: that it runs, measures both profiles and puts the machine's
// settings back - its numbers are a VM's, not a finding.
func (r *report) bench(g *guest) {
	before, _ := g.run(`sysctl -n vm.swappiness; swapon --show=NAME --noheadings`, "")
	// The kernel's lines while the bench ran are left out of the journal's errors (withoutBenchOOM):
	// only when both ends were read - a window from 0 would hide every kernel error since boot.
	start, serr := g.uptime()
	out, err := g.run(`construct bench --rounds 1 --seconds 5 2>&1 | tail -6`, "")
	if end, eerr := g.uptime(); serr == nil && eerr == nil {
		r.benchWindow = [2]float64{start, end}
	}
	after, _ := g.run(`sysctl -n vm.swappiness; swapon --show=NAME --noheadings`, "")
	r.add("construct bench", err == nil && strings.Contains(out, "wakeup latency p99") && before == after, oneLine(out)+errText(err))
}

// gtkViewAbout is what each of gtkViews validates, for its needle.
// gtkLightMeasured are the GTK views gtkLight measures in the light scheme.
var gtkLightMeasured = []string{"gtk-popover", "gtk-tooltip", "gtk-dialog", "gtk-maximized", "gtk-banner", "gtk-destructive"}

var gtkViewAbout = map[string]struct {
	about string
	rules []string
}{
	"gtk-popover":     {"Text Editor's primary menu, a popover: a surface of its own on h with the ring", []string{"S2"}},
	"gtk-tooltip":     {"A tooltip over Text Editor's headerbar: h with the ring, its text readable", []string{"S2", "C2"}},
	"gtk-dialog":      {"A libadwaita dialog, Text Editor's preferences: h with the ring and a shadow by level, its groups and rows", []string{"S2", "TY4", "TY5"}},
	"gtk-maximized":   {"Text Editor maximized: no ring, no radius, no shadow", []string{"S3"}},
	"gtk-banner":      {"A warning banner in Text Editor, a file it has open changed on disk: the banner's button the view's one primary", []string{"C3", "S3"}},
	"gtk-destructive": {"Text Editor's confirmation before it quits with a change unsaved: an alert dialog with the destructive response", []string{"R2", "C3", "S2"}},
	"gtk-hover":       {"Text Editor's maximize button under the pointer: GTK's hover, a step from rest in a colour the palette allows", []string{"S2", "C1"}},
	"gtk-pressed":     {"Text Editor's maximize button held down: GTK's active, a step from hover in a colour the palette allows", []string{"S2", "C1"}},
	"gtk-focus":       {"Text Editor's preferences after Tab: GTK's focus outline, the accent, is what the key focus changed", []string{"F2", "C8"}},
}

// gtkViews are libadwaita's own surfaces the shell views do not reach: a popover, a tooltip, a
// dialog, a warning banner, a maximized window, and a destructive confirmation, in Text Editor and
// Files. They are screenshots for the needles; each passes when what opens it worked. light shoots
// them in the light scheme, named -light: only Settings exercised light's own rules (the sheet,
// the lines inside a state, the light accent) before, and every other GTK view ran dark. Its fixed
// sleeps are the needles' settles: GTK draws a popover, a tooltip, a dialog, a state or a scheme
// some frames after what asked for it, and nothing outside the app says when.
func (r *report) gtkViews(v *qemu.VM, g *guest, l *lf, light bool) {
	const id = "org.gnome.TextEditor.desktop"
	suffix := ""
	if light {
		suffix = "-light"
		_, _ = g.run(asLive+`gsettings set org.gnome.desktop.interface color-scheme default`, "")
		defer func() {
			_, _ = g.run(asLive+`gsettings set org.gnome.desktop.interface color-scheme prefer-dark`, "")
			time.Sleep(2 * time.Second)
		}()
		time.Sleep(2 * time.Second)
	}
	if ok, detail := g.runApp(app{id, 20 * time.Second}); !ok {
		r.add("view:gtk"+suffix, false, detail)
		return
	}
	time.Sleep(3 * time.Second)
	shot := func(base string) {
		a := gtkViewAbout[base]
		about, rules := a.about, a.rules
		if light {
			// The light window's own rules: no bright accent, and but maximized, on the desk with
			// the ring line.
			about, rules = "In the light scheme: "+about, slices.Concat(rules, []string{"C2"})
			if base != "gtk-maximized" {
				rules = append(rules, "S5")
			}
		}
		// The focus ring is measured in both schemes; the light window's surfaces in the light
		// one, for the views whose window gtkLight knows.
		var measure func(*lf, string, image.Image)
		switch {
		case base == "gtk-focus":
			measure = (*lf).gtkFocus
		case light && slices.Contains(gtkLightMeasured, base):
			measure = (*lf).viewGTKLight
		}
		l.shot(viewMeta{base + suffix, needle.GroupGTK, about, rules}, measure)
	}
	windows := func() int {
		n, _ := g.eval(`global.get_window_actors().length`)
		k, _ := strconv.Atoi(n)
		return k
	}
	var frame struct{ X, Y, W, H int }
	if err := g.evalJSON(fmt.Sprintf(`const w = lfAppWindow(%q);
		w.activate(global.get_current_time()); return lfWindow(w);`, id), &frame); err != nil {
		r.add("view:gtk"+suffix, false, err.Error())
		return
	}
	time.Sleep(time.Second)
	// F10 opens a GTK window's primary menu: a popover, its own surface.
	before := windows()
	_ = v.Key("f10")
	time.Sleep(2 * time.Second)
	r.add("view:gtk-popover"+suffix, windows() > before, fmt.Sprintf("%d surfaces, %d before F10", windows(), before))
	shot("gtk-popover")
	_ = v.Key("esc")
	time.Sleep(time.Second)
	sw, sh := l.stageW, l.stageH
	// The headerbar's maximize button under the pointer, then held down: GTK's hover and active,
	// which no key draws. GTK 4's window controls have no tooltip to cover them. The press is
	// released on the button, which maximizes the window, undone after: released anywhere else, it
	// is a drag of the headerbar, and moved the window off its frame. Two moves, as for the tooltip
	// below: GTK takes hover from motion inside the widget.
	maxBtn := pixels.Rect{X: frame.X + frame.W - 71, Y: frame.Y + 13, W: 20, H: 20}
	cx, cy := maxBtn.X+maxBtn.W/2, maxBtn.Y+maxBtn.H/2
	_ = v.PointTo(absPoint(cx-6, cy, sw, sh))
	time.Sleep(300 * time.Millisecond)
	err := v.PointTo(absPoint(cx, cy, sw, sh))
	l.awaitButton(v, "gtk-popover"+suffix, maxBtn)
	r.add("view:gtk-hover"+suffix, err == nil, fmt.Sprintf("the pointer over the maximize button at (%d, %d)%s", cx, cy, errText(err)))
	shot("gtk-hover")
	l.buttonState("gtk-hover"+suffix, "gtk-popover"+suffix, maxBtn)
	err = v.Button(true)
	l.awaitButton(v, "gtk-hover"+suffix, maxBtn)
	r.add("view:gtk-pressed"+suffix, err == nil, "the maximize button held down"+errText(err))
	shot("gtk-pressed")
	l.buttonState("gtk-pressed"+suffix, "gtk-hover"+suffix, maxBtn)
	_ = v.Button(false)
	time.Sleep(time.Second)
	_ = g.evalJSON(fmt.Sprintf(`lfAppWindow(%q).unmaximize(); return true;`, id), new(bool))
	_ = v.PointTo(16000, 30000)
	time.Sleep(time.Second)
	// The pointer over the headerbar's New Tab button, the second from the start, until GTK shows
	// its tooltip; GTK 4's window controls have none. Two moves: GTK starts the tooltip's timer on
	// motion inside the widget.
	before = windows()
	x, y := frame.X+105, frame.Y+23
	_ = v.PointTo(absPoint(x-6, y, sw, sh))
	time.Sleep(300 * time.Millisecond)
	_ = v.PointTo(absPoint(x, y, sw, sh))
	time.Sleep(3 * time.Second)
	r.add("view:gtk-tooltip"+suffix, windows() > before, fmt.Sprintf("%d surfaces with the pointer at (%d, %d), %d before", windows(), x, y, before))
	shot("gtk-tooltip")
	_ = v.PointTo(16000, 30000)
	time.Sleep(time.Second)
	// A libadwaita dialog: Text Editor's preferences, by its shortcut. win.show-preferences is a
	// widget action, which GTK does not export on the bus.
	err = v.Key("ctrl", "comma")
	time.Sleep(2 * time.Second)
	r.add("view:gtk-dialog"+suffix, err == nil, "Ctrl+, in Text Editor"+errText(err))
	shot("gtk-dialog")
	// Tab moves the key focus in the dialog, and GTK draws its focus outline only once the
	// keyboard has moved it: the outline is what changed against gtk-dialog.
	err = v.Key("tab")
	time.Sleep(time.Second)
	r.add("view:gtk-focus"+suffix, err == nil, "Tab in the dialog"+errText(err))
	shot("gtk-focus")
	_ = v.Key("esc")
	time.Sleep(time.Second)
	// A window maximized: no ring, no radius, no shadow (S3).
	if err := g.evalJSON(fmt.Sprintf(`lfAppWindow(%q).maximize(); return true;`, id), new(bool)); err != nil {
		r.add("view:gtk-maximized"+suffix, false, err.Error())
	} else {
		time.Sleep(2 * time.Second)
		r.add("view:gtk-maximized"+suffix, true, "Text Editor maximized")
		shot("gtk-maximized")
		l.maximized(id, "gtk-maximized"+suffix)
		_ = g.evalJSON(fmt.Sprintf(`lfAppWindow(%q).unmaximize(); return true;`, id), new(bool))
		time.Sleep(time.Second)
	}
	// A warning: a file the editor has open changes on disk, and it says so in a banner.
	const changed = "/tmp/construct-banner.txt"
	_, err = g.run(asLive+`sh -c 'printf "one\n" > `+changed+`'`, "")
	if err == nil {
		err = g.evalJSON(fmt.Sprintf(`Shell.AppSystem.get_default().lookup_app(%q).get_app_info().launch_uris([%q], null); return true;`, id, "file://"+changed), new(bool))
	}
	if err == nil {
		time.Sleep(4 * time.Second)
		_, err = g.run(asLive+`sh -c 'printf "two\n" >> `+changed+`'`, "")
		time.Sleep(3 * time.Second)
	}
	r.add("view:gtk-banner"+suffix, err == nil, "a file Text Editor has open, changed on disk"+errText(err))
	shot("gtk-banner")
	// The editor is stopped without an answer to anything it asks: nothing it holds is anyone's.
	stopEditor := func() {
		pids, _ := g.eval(fmt.Sprintf(`Shell.AppSystem.get_default().lookup_app(%q).get_pids().join(" ")`, id))
		// A string comes back JSON-quoted.
		if pids = strings.Trim(pids, `" `); pids != "" {
			_, _ = g.run(`kill `+pids, "")
			// Gone, and gone from the shell: the next start must not find the old window.
			until(2*time.Second, 250*time.Millisecond, func() bool {
				_, err := g.run(`kill -0 `+pids+` 2>/dev/null`, "")
				return err != nil && g.windows(id) == 0
			})
		}
		// Killed, the editor sometimes saves its session and the unsaved document first, and the
		// next start restores them under a "Draft Changes Restored" banner: gtk-destructive-light
		// had it in one run and not the next. Each start is a fresh editor.
		_, _ = g.run(`rm -rf /var/home/live/.local/share/org.gnome.TextEditor`, "")
	}
	// A destructive confirmation: a new document typed into, Text Editor asked to quit asks first,
	// a libadwaita alert with Discard as the destructive response; Escape answers Cancel. A fresh
	// editor, not the banner's: the banner the changed file raises came and went with the timing,
	// and the view differed from its needle by it. The alert draws inside the window, no surface
	// of its own: that the editor still has a window is what says it waits on the answer.
	stopEditor()
	if ok, detail := g.runApp(app{id, 20 * time.Second}); !ok {
		r.add("view:gtk-destructive"+suffix, false, detail)
		return
	}
	time.Sleep(3 * time.Second)
	err = v.TypeText("construct")
	if err == nil {
		time.Sleep(time.Second)
		_, err = g.eval(fmt.Sprintf(`Shell.AppSystem.get_default().lookup_app(%q).request_quit(); true`, id))
	}
	time.Sleep(2 * time.Second)
	open := "0"
	if err == nil {
		open, err = g.eval(fmt.Sprintf(`Shell.AppSystem.get_default().lookup_app(%q).get_n_windows()`, id))
	}
	r.add("view:gtk-destructive"+suffix, err == nil && open != "0", "Text Editor asked to quit with a change unsaved: "+open+" windows still open"+errText(err))
	shot("gtk-destructive")
	_ = v.Key("esc")
	time.Sleep(time.Second)
	stopEditor()
}

// viewsTime is the moment the views are shot at: the calendar's month and its today, the date
// heading and the clock's width - which the date menu hangs centred under - are each the same in
// every run, so a view differs from its needle by what changed in the image and not by the day.
// Within the hour the clock keeps its width: the top bar's figures are tabular.
const viewsTime = "2026-10-05 10:10:00"

// holdReadings stops Vitals' readings in the top bar and sets each to the same text: they change
// width as they change value (fixed-widths is off), and every item left of them - the clock, and
// the date menu hung under it - moves with them, so a view differed from its needle by how busy
// the machine was. What the readings say is left out of every comparison (needleActors).
func (g *guest) holdReadings() error {
	var held int
	err := g.evalJSON(`const v = Main.panel.statusArea.vitalsMenu;
if (!v)
    return -1;
v._destroyTimer();
v._querySensors = () => {};
const labels = Object.values(v._hotLabels);
labels.forEach(l => l.set_text('00'));
return labels.length;`, &held)
	switch {
	case err != nil:
		return fmt.Errorf("holding Vitals' readings: %w", err)
	case held < 1:
		return fmt.Errorf("holding Vitals' readings: %d in the bar", held)
	}
	return nil
}

// fixClock sets the guest's clock to viewsTime, NTP off so nothing sets it back.
func (g *guest) fixClock() error {
	_, err := g.run(`timedatectl set-ntp false && timedatectl set-time "`+viewsTime+`"`, "")
	return err
}

// sandboxedOK reads "unit state exposure" lines: each unit active, its exposure 2.0 at most.
func sandboxedOK(out string) bool {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		return false
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 3 || f[1] != "active" {
			return false
		}
		if v, err := strconv.ParseFloat(f[2], 64); err != nil || v > 2.0 {
			return false
		}
	}
	return true
}

// sshOnNetworkScript sees, as a machine on the network does - a namespace behind a veth, as the
// firewall's check, under names of its own since deleting that one's is asynchronous - what the
// firewall lets through and logs, and sshd.service: off until started, then answering on port 22
// with ML-KEM and the hybrid ML-DSA-44 with Ed25519 host key to the image's own client, and
// refusing a client that offers X25519 alone; keys only, PAM asked for the account and the session
// alone. A broadcast and an unasked port come first, so that the log's verdict on each is about
// this script's packets. sshd_config's keywords have no case, and OpenSSH's -T has printed them in
// both.
const sshOnNetworkScript = `echo enabled=$(systemctl is-enabled sshd.service); ` +
	`nft list chain inet construct input | grep -q 3389; echo rdp=$?; ` +
	`ip netns add sshtest && ip link add ssh0 type veth peer name ssh1 netns sshtest && ` +
	`ip addr add 10.99.1.1/24 dev ssh0 && ip link set ssh0 up && ` +
	`ip -n sshtest addr add 10.99.1.2/24 dev ssh1 && ip -n sshtest link set ssh1 up; ` +
	`ip netns exec sshtest curl -s -o /dev/null -m 3 telnet://10.99.1.1:22; echo before=$?; ` +
	`ip netns exec sshtest python3 -c "import socket; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); ` +
	`s.setsockopt(socket.SOL_SOCKET,socket.SO_BROADCAST,1); s.sendto(b'x',('10.99.1.255',9997))"; ` +
	`ip netns exec sshtest curl -s -o /dev/null -m 3 telnet://10.99.1.1:9998; sleep 1; ` +
	`journalctl -q -k -b -g 'construct-fw drop: .*DPT=9998' -o cat | grep -q .; echo logged=$?; ` +
	`journalctl -q -k -b -g 'construct-fw drop: .*DPT=9997' -o cat | grep -q .; echo broadcast=$?; ` +
	`systemctl start sshd.service; echo start=$?; ` +
	`ip netns exec sshtest timeout 5 bash -c 'exec 3<>/dev/tcp/10.99.1.1/22; head -1 <&3'; ` +
	`echo keys=$(ls /etc/ssh/ssh_host_*_key); ` +
	`sshd -T | tr A-Z a-z | grep -E '^(kexalgorithms|hostkeyalgorithms|passwordauthentication|kbdinteractiveauthentication|permitemptypasswords|usepam) '; ` +
	`ip netns exec sshtest ssh -v -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null ` +
	`nobody@10.99.1.1 true 2>&1 | tr -d '\r' | grep -oE 'kex: algorithm: [^ ]+|Server host key: [^ ]+'; ` +
	`ip netns exec sshtest ssh -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null ` +
	`-o KexAlgorithms=curve25519-sha256 nobody@10.99.1.1 true 2>&1 | grep -q 'no matching key exchange'; echo classical=$?; ` +
	`systemctl stop sshd.service; ip netns del sshtest`

// sshLoginIsSession is the verdict on an SSH login's cgroup and its logind session's PAM service:
// a session scope under the user's slice, which sshd registered.
func sshLoginIsSession(out string) bool {
	cgroup, service, _ := strings.Cut(out, "\n")
	scope, ok := strings.CutPrefix(cgroup, "0::/user.slice/user-0.slice/session-")
	return ok && strings.HasSuffix(scope, ".scope") && strings.TrimSpace(service) == "sshd"
}

// sshOnNetworkOK is the verdict on what sshOnNetworkScript wrote.
func sshOnNetworkOK(out string) bool {
	for _, want := range []string{
		"enabled=disabled\n", "rdp=1\n", "before=7\n", "logged=0\n", "broadcast=1\n", "start=0\n", "SSH-2.0-",
		"keys=/etc/ssh/ssh_host_ed25519_key /etc/ssh/ssh_host_mldsa44_ed25519_key\n",
		"kexalgorithms mlkem768x25519-sha256,", "hostkeyalgorithms ssh-mldsa44-ed25519,ssh-ed25519\n", "passwordauthentication no\n",
		"kbdinteractiveauthentication no\n", "permitemptypasswords no\n", "usepam yes\n",
		"kex: algorithm: mlkem768x25519-sha256\n", "Server host key: ssh-mldsa44-ed25519\n", "classical=0\n",
	} {
		if !strings.Contains(out, want) {
			return false
		}
	}
	return true
}
