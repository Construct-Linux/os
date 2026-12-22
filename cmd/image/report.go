package main

import (
	"encoding/base64"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/needle"
	"github.com/Construct-Linux/os/internal/qemu"
)

type result struct {
	name, detail string
	ok           bool
	// skipped is a check this machine cannot run, said so rather than passed.
	skipped bool
	// took is the time from the check before it, or the run's start, to it.
	took time.Duration
}

type report struct {
	dir string
	// user is whose session the user-unit check reads: live on the test disk; none on the
	// lifecycle's installed machine, where GDM waits for the person's password.
	user    *account.User
	results []result
	// scale is how many physical pixels a stage pixel is in its screenshots: 0 is 1.
	scale int
	// views are the specs of the views shot so far, by name: lf's checks count on them.
	views map[string]*needle.Spec
	// sweeps are C3's sweep of each view, for look.json.
	sweeps map[string]lookSweep
	screen shotImage
	// pal is the guest's palette once lf has read it: a view's noise counts its colours.
	pal *lfPalette
	// benchWindow is when construct bench ran, in seconds since the guest's boot: the kernel's
	// out-of-memory report it provokes on purpose is not an error of the image's.
	benchWindow [2]float64
	// castWindow is when the screen was recorded: PipeWire's report of the format the VM's stream
	// could not give the recorder, before the one it could, is not an error of the image's.
	castWindow [2]float64
	// sleepWindow is from just before the suspend to the guest answering after it: a login of the
	// harness's that systemd refused while the sessions were frozen is not an error of the image's.
	sleepWindow [2]float64
	// last is when the check before the next one was recorded, the run's start before the first:
	// a report not told when its run began times its first check from itself.
	last time.Time
}

// took is the time since the check before, which the check now recorded ends.
func (r *report) took() time.Duration {
	now := time.Now()
	if r.last.IsZero() {
		r.last = now
	}
	d := now.Sub(r.last)
	r.last = now
	return d
}

func (r *report) add(name string, ok bool, detail string) {
	r.results = append(r.results, result{name: name, detail: detail, ok: ok, took: r.took()})
	mark := "PASS"
	if !ok {
		mark = "FAIL"
	}
	fmt.Printf("%s %-36s %s\n", mark, name, detail)
}

// skip records a check that could not run here, and why: never a pass, never silent.
func (r *report) skip(name, why string) {
	r.results = append(r.results, result{name: name, detail: why, ok: true, skipped: true, took: r.took()})
	fmt.Printf("SKIP %-36s %s\n", name, why)
}

// save writes data into the report as name, a path under its directory; one it cannot write is a
// failure of its own, as a shot is, since the report names the file for a person to read.
func (r *report) save(name, data string) {
	path := filepath.Join(r.dir, name)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte(data), 0o644)
	}
	if err != nil {
		r.add("file "+name, false, err.Error())
	}
}

// guestFile copies the guest's file at path into the report as name; one it cannot copy is a
// failure, as a shot is.
func (r *report) guestFile(path, name string, g *guest) {
	out, err := g.run("base64 -w0 "+path, "")
	if err == nil {
		var b []byte
		if b, err = base64.StdEncoding.DecodeString(strings.TrimSpace(out)); err == nil {
			r.save(name, string(b))
			return
		}
	}
	r.add("file "+name, false, err.Error())
}

// shot saves the screen as name.png and is its image, nil when it cannot take it: a failure of its
// own, since the report names the file for a person to look at. The image is also the report's
// screen, which lf measures instead of decoding the file again.
func (r *report) shot(v *qemu.VM, name string) image.Image {
	img, err := v.Shot(filepath.Join(r.dir, name+".png"))
	r.screen = shotImage{}
	if err != nil {
		r.add("screenshot "+name, false, err.Error())
		return nil
	}
	r.screen = shotImage{name, img}
	return img
}

// shotImage is the newest screenshot shot took, by its name.
type shotImage struct {
	name string
	img  image.Image
}

// write adds what the system says about itself - failed units, core dumps, the journal's errors
// - and writes the report; it fails when any scenario or system check did.
func (r *report) write(g *guest) error {
	if g != nil {
		r.system(g)
	}
	var b strings.Builder
	checks := make([]harness.Check, 0, len(r.results))
	bad, skipped := 0, 0
	// A check's seconds are the run's milliseconds at it less those at the check before, each cut
	// to the whole ms: rounded alone, a run's checks add up to more than it took.
	var at time.Duration
	for _, x := range r.results {
		before := at.Milliseconds()
		at += x.took
		c := harness.Check{Name: x.name, Status: harness.Pass, Detail: x.detail, Seconds: float64(at.Milliseconds()-before) / 1000}
		switch {
		case x.skipped:
			c.Status = harness.Skip
			skipped++
		case !x.ok:
			c.Status = harness.Fail
			bad++
		}
		checks = append(checks, c)
		fmt.Fprintf(&b, "%s %s: %s\n", strings.ToUpper(string(c.Status)), x.name, x.detail)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "report.txt"), []byte(b.String()), 0o644); err != nil {
		return err
	}
	if err := harness.Write(r.dir, checks); err != nil {
		return err
	}
	ran := len(r.results) - skipped
	fmt.Printf("%d/%d passed, %d skipped; screenshots and journal-errors.txt in %s\n", ran-bad, ran, skipped, r.dir)
	if bad > 0 {
		return fmt.Errorf("%d checks failed", bad)
	}
	return nil
}

// system adds what the machine says about itself: failed units, core dumps, the journal's errors.
//
// Each check passes only on an answer: a guest that no longer answers over SSH says nothing, which
// is not that nothing failed.
func (r *report) system(g *guest) {
	failed, failedErr := g.run(`systemctl --failed --no-legend --plain | awk '{print $1}'`, "")
	// EXE is the next-to-last column; the last is the core's size.
	dumps, dumpsErr := g.run(`coredumpctl --no-pager --no-legend list 2>/dev/null | awk '{print $(NF-1)}' | sort | uniq -c`, "")
	// The boot's whole journal, fetched once for what needs it.
	whole := sync.OnceValues(func() (string, error) { return g.run(`journalctl -b -q --no-pager -o short-monotonic`, "") })
	if strings.TrimSpace(dumps) != "" {
		info, _ := g.run(`coredumpctl --no-pager info 2>&1`, "")
		// A crashed shell's JavaScript stack - which extension's code called into C last - is
		// logged as it dies, below error priority; the native stack alone stops at GJS.
		js, _ := g.run(`journalctl -b --no-pager -o cat _COMM=gnome-shell | grep -A80 'Stack trace for context' || true`, "")
		r.save("coredumps.txt", js+"\n"+info)
		// The whole journal: a core's error is logged once it is written, so journal-context.txt's
		// seconds before it can miss the crash - Code's was 73 s earlier (issue #135) - and the
		// release builder's machine is gone after the run.
		if all, err := whole(); err == nil {
			r.save("journal.txt", all)
		}
	}
	errs, errsErr := g.run(`journalctl -b -p err -q --no-pager -o short-monotonic`, "")
	// What GNOME Shell logs below error priority but is a bug all the same: an extension's
	// exception, an actor used after it was destroyed (both typical of a lock/unlock cycle, which
	// disables and enables every extension), a cursor the theme lacks, and St's CSS warnings - a
	// property the theme writes that the shell ignores ("at line L, col C" of its stylesheet).
	journal, shellErr := g.run(`journalctl -b --no-pager -o cat _COMM=gnome-shell`, "")
	shell, lines, where := shellLog(journal)
	r.save("shell-log.txt", shell)
	detail := fmt.Sprintf("%d lines in shell-log.txt: %s", lines, oneLine(firstLine(shell)))
	if where != "" {
		detail += " (" + where + ")"
	}
	r.add("shell log", shellErr == nil && lines == 0, detail+errText(shellErr))
	r.add("system units", failedErr == nil && strings.TrimSpace(failed) == "", "failed: "+oneLine(failed)+errText(failedErr))
	// Each failed unit's own log, while the machine that has it is still up.
	for _, u := range strings.Fields(failed) {
		log, _ := g.run("journalctl -b --no-pager -n 60 -u "+u, "")
		r.save(filepath.Join("units", u+".log"), log)
	}
	if r.user != nil {
		userFailed, err := g.run(`set -o pipefail; systemctl --user -M `+r.user.Name+`@ --failed --no-legend --plain | awk '{print $1}'`, "")
		r.add("user units", err == nil && strings.TrimSpace(userFailed) == "", "failed: "+oneLine(userFailed)+errText(err))
	}
	r.add("core dumps", dumpsErr == nil && strings.TrimSpace(dumps) == "", oneLine(dumps)+errText(dumpsErr))
	// A PAM file that includes one the image does not have fails every authentication through it,
	// and says so only in the journal.
	pam, pamErr := g.run(`journalctl -b --no-pager -o cat | grep -E 'unable to open config for' | sort -u || true`, "")
	r.add("pam", pamErr == nil && strings.TrimSpace(pam) == "", oneLine(pam)+errText(pamErr))
	errs = withoutBenchOOM(errs, r.benchWindow)
	errs = withoutCastFormats(errs, r.castWindow)
	errs = withoutFrozenLogins(errs, r.sleepWindow)
	r.save("journal-errors.txt", errs)
	// What every error came after and with: an error line alone - a read cut short by a process
	// killed, say - does not name what was killed, and a failure only the release builder's
	// timing shows cannot be booted again to look.
	if strings.TrimSpace(errs) != "" {
		if all, err := whole(); err == nil {
			r.save("journal-context.txt", aroundErrors(all, errs, 5, 2))
		}
	}
	// An error in the journal is a fault of the image's, whoever logged it: none is expected. -q, or
	// an empty journal reads "-- No entries --".
	errLines := strings.Count(strings.TrimSpace(errs), "\n")
	if strings.TrimSpace(errs) != "" {
		errLines++
	}
	r.add("journal errors", errsErr == nil && errLines == 0, fmt.Sprintf("%d in journal-errors.txt: %s", errLines, oneLine(firstLine(errs)))+errText(errsErr))
	// Where the boot's time went, for every build: the total in the report, the chain to the
	// desktop and the slowest units in boot.txt. Not a gate - a VM's numbers are not a machine's -
	// but a baseline to compare builds by.
	boot, bootErr := g.run(`systemd-analyze time; echo; systemd-analyze critical-chain graphical.target; echo; systemd-analyze blame | head -30`, "")
	// The initrd's own timeline, which systemd-analyze's chain does not show: on a stick's first
	// boot it makes /var, and where that time goes is in its journal.
	initrd, _ := g.run(`journalctl -b -o short-monotonic --no-pager | sed '/Switching root/q'`, "")
	r.save("initrd.txt", initrd)
	// The session's own chain, which the system's stops short of: what the user manager started
	// for the person, and how long each took.
	if r.user != nil {
		session, _ := g.run(asUser(r.user.Name, r.user.UID)+`sh -c 'systemd-analyze --user time; echo; systemd-analyze --user critical-chain graphical-session.target; echo; systemd-analyze --user blame | head -20' 2>&1`, "")
		boot += "\n== the session (" + r.user.Name + ") ==\n" + session
	}
	r.save("boot.txt", boot)
	r.add("boot time", bootErr == nil, oneLine(firstLine(boot))+errText(bootErr))
	r.shellStartup(g)
	// Plymouth's own log, when the disk was built to boot with plymouth.debug.
	if ply, err := g.run("cat /var/log/plymouth-debug.log", ""); err == nil && ply != "" {
		r.save("plymouth-debug.log", ply)
	}

}

// shellBug is what GNOME Shell logs below error priority that is a bug all the same (system says
// which), and stackFrame a line of the JavaScript stack GJS logs after a warning.
var (
	shellBug   = regexp.MustCompile(`JS ERROR|already disposed|Could not load cursor|at line [0-9]+, col [0-9]+`)
	stackFrame = regexp.MustCompile(`^(== Stack trace for context|#[0-9]+\s)`)
)

// shellLog is the shell's journal cut to its bugs, each with the stack GJS logged after it, how
// many bugs, and the first frame that names an extension's file - the stack's own first frames
// are the shell's, through which the extension's code called - or else the first frame.
func shellLog(journal string) (log string, bugs int, where string) {
	var kept []string
	var first string
	inStack := false
	for l := range strings.Lines(journal) {
		l = strings.TrimRight(l, "\n")
		switch {
		case shellBug.MatchString(l):
			bugs++
			inStack = true
		case inStack && stackFrame.MatchString(l):
			if f := strings.Fields(l); len(f) > 3 && strings.HasPrefix(l, "#") {
				frame := f[3]
				if first == "" {
					first = frame
				}
				if where == "" && strings.Contains(frame, "/extensions/") {
					where = frame[strings.Index(frame, "/extensions/")+len("/extensions/"):]
				}
			}
		default:
			inStack = false
			continue
		}
		kept = append(kept, l)
	}
	if where == "" {
		where = first
	}
	if len(kept) == 0 {
		return "", 0, ""
	}
	return strings.Join(kept, "\n") + "\n", bugs, where
}

func firstLine(s string) string {
	return strings.SplitN(strings.TrimSpace(s), "\n", 2)[0]
}

func lastLine(s string) string { return lastLines(s, 1) }

// lastLines is the last n lines of what s says, the space around it left out.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return " (" + err.Error() + ")"
}

// aroundErrors is journal's lines from before seconds ahead of each of errs' lines to after
// seconds past it, by their monotonic stamps, a "--" between windows apart.
func aroundErrors(journal, errs string, before, after float64) string {
	var at []float64
	for _, line := range strings.Split(errs, "\n") {
		if t, ok := monotonic(line); ok {
			at = append(at, t)
		}
	}
	var b strings.Builder
	in := false
	for _, line := range strings.Split(journal, "\n") {
		t, ok := monotonic(line)
		if !ok {
			continue
		}
		near := slices.ContainsFunc(at, func(e float64) bool { return t >= e-before && t <= e+after })
		if !near && in {
			b.WriteString("--\n")
		}
		if near {
			b.WriteString(line + "\n")
		}
		in = near
	}
	return b.String()
}

// monotonic is the seconds since boot a journalctl -o short-monotonic line starts with.
func monotonic(line string) (float64, bool) {
	var t float64
	_, err := fmt.Sscanf(strings.TrimLeft(line, "[ "), "%f]", &t)
	return t, err == nil
}

// withoutCastFormats is the journal's errors (short-monotonic) without PipeWire's lines while the
// screen was recorded: the recorder asks the screen's stream for DMA-BUF formats first, which a
// VM without a GPU cannot give, and PipeWire logs the refused format - its context a screenful
// of it, its link, core and client node a line each - before the stream falls back to one it can
// (the recording is checked by its file). Any other error then stays, and PipeWire's at any other
// time.
func withoutCastFormats(errs string, window [2]float64) string {
	if window[1] == 0 {
		return errs
	}
	var kept []string
	for _, line := range strings.Split(errs, "\n") {
		if at, ok := monotonic(line); ok && at >= window[0] && at <= window[1] &&
			strings.Contains(line, " pipewire[") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// withoutFrozenLogins is the journal's errors (short-monotonic) without the harness's own root
// logins that systemd refused while the machine went to sleep: systemd-sleep freezes user.slice
// before the kernel sleeps and thaws it after, the harness logs in over and over to see the guest
// go and come back, and a login that lands while the slice is frozen gets no session scope -
// systemd's "Cannot start frozen unit Session N of User root", pam_systemd's
// UnitAllocationFailed. The last of those logins to end has logind stop root's manager and runtime
// directory ten seconds later, which systemd refuses too when that falls due in the freeze. Any
// other error then stays, and the same refusal at any other time.
func withoutFrozenLogins(errs string, window [2]float64) string {
	if window[1] == 0 {
		return errs
	}
	var kept []string
	for _, line := range strings.Split(errs, "\n") {
		if at, ok := monotonic(line); ok && at >= window[0] && at <= window[1] && frozenLogin(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func frozenLogin(line string) bool {
	return strings.Contains(line, " systemd[1]: Cannot start frozen unit Session ") && strings.Contains(line, " of User root.") ||
		strings.HasSuffix(line, " systemd[1]: Cannot stop frozen unit User Manager for UID 0.") ||
		strings.HasSuffix(line, " systemd[1]: Cannot stop frozen unit User Runtime Directory /run/user/0.") ||
		strings.Contains(line, " pam_systemd(sshd:session): ") && strings.Contains(line, "io.systemd.Login.UnitAllocationFailed")
}

// withoutBenchOOM is the journal's errors (short-monotonic) without the kernel's lines while
// construct bench ran: its memory test asks for more than there is, and the kernel's report of
// the stress-ng worker it kills for that is the measurement, not a fault. Any other error then -
// a unit's, a service's - stays.
func withoutBenchOOM(errs string, window [2]float64) string {
	if window[1] == 0 {
		return errs
	}
	var kept []string
	for _, line := range strings.Split(errs, "\n") {
		if at, ok := monotonic(line); ok && at >= window[0] && at <= window[1] && strings.Contains(line, " kernel: ") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
