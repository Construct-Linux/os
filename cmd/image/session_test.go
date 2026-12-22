package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Construct-Linux/os/internal/qemu"
)

// sessionMachine is a QEMU of fs's started in a directory of the test's, whose keys and screens
// reach fs.fm.
func sessionMachine(t *testing.T, fs *fakeShell) *qemu.VM {
	t.Helper()
	d, err := qemu.LockDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Unlock() })
	v, err := qemu.Machine{Memory: "1G", Dir: d}.Start()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// keysAt runs f in a synctest bubble and answers how long into it each key fm's QEMU was sent
// reached it, to the millisecond.
func keysAt(t *testing.T, fm *fakeVM, f func()) []time.Duration {
	var keys atomic.Int64
	fm.sent = func(cmd map[string]any) {
		if cmd["execute"] == "send-key" {
			keys.Add(1)
		}
	}
	var at []time.Duration
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var done atomic.Bool
		var wg sync.WaitGroup
		wg.Go(func() {
			for seen := int64(0); !done.Load(); time.Sleep(time.Millisecond) {
				for ; seen < keys.Load(); seen++ {
					at = append(at, time.Since(start))
				}
			}
		})
		f()
		done.Store(true)
		wg.Wait()
	})
	return at
}

// keydSession is the session keyd's check drives: its probe's window, opened first for Super+V, C
// and X and again for Super+T and W, has the focus from the third time it is asked (when focus
// says it gets it at all) and writes what it held from the third time it is read; the overview
// is open or not, and Super+A opens the app grid or not.
type keydSession struct {
	focus     [2]bool
	overview  bool
	grid      bool
	probe     int
	asked     int
	read      int
	probeSays [2]string
}

func (k *keydSession) sh(script, _ string) (string, int) {
	switch script {
	case `systemctl is-active keyd.service`:
		return "active\n", 0
	case `rm -f ` + keydProbeOut:
		k.read = 0
	case `cat ` + keydProbeOut:
		if k.read++; k.read < 3 || k.probe == 0 {
			return "", 1
		}
		return k.probeSays[k.probe-1], 0
	}
	return "", 0
}

func (k *keydSession) js(src string) (any, bool) {
	switch {
	case strings.Contains(src, "keyd-probe.py chords"):
		k.probe, k.asked = 2, 0
		return true, true
	case strings.Contains(src, "keyd-probe.py"):
		k.probe, k.asked = 1, 0
		return true, true
	case strings.Contains(src, keydProbeTitle):
		k.asked++
		focused := k.probe > 0 && k.focus[k.probe-1] && k.asked >= 3
		if strings.Contains(src, ".join()") {
			return map[bool]string{true: "true", false: ""}[focused], true
		}
		return fmt.Sprint(focused), true
	case strings.Contains(src, "String(Main.overview.visible)"):
		return fmt.Sprint(k.overview), true
	case strings.Contains(src, "_stateAdjustment.value > 1.5"):
		if strings.Contains(src, "return String(") {
			return fmt.Sprint(k.grid), true
		}
		return k.grid, true
	case strings.Contains(src, "quickSettings.menu.isOpen"):
		return "true", true
	case strings.Contains(src, "get_windows().length"):
		return 0, true
	}
	return nil, false
}

// keyd's checks pass only when each chord did what it is for, and fail saying so when the probe's
// window never took the focus; every key reaches the machine 400 ms or more after the one before,
// the time a chord's clipboard transfer takes before the next one stands on it.
func TestKeydChecksEachChord(t *testing.T) {
	const paste, chords, shell = "keyd: Super+V, C, X", "keyd: Super+T, W", "shell: Super+A, S"
	all := keydSession{focus: [2]bool{true, true}, grid: true}
	for _, c := range []struct {
		name string
		edit func(*keydSession)
		want map[string]bool
	}{
		{"all", func(*keydSession) {}, map[string]bool{paste: true, chords: true, shell: true}},
		{"the overview opened", func(k *keydSession) { k.overview = true }, map[string]bool{paste: false, chords: true, shell: true}},
		{"no app grid", func(k *keydSession) { k.grid = false }, map[string]bool{paste: true, chords: true, shell: false}},
		{"the probe never had the focus", func(k *keydSession) { k.focus[0] = false }, map[string]bool{"keyd": false}},
		{"the second probe never had the focus", func(k *keydSession) { k.focus[1] = false }, map[string]bool{paste: true, chords: false}},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := all
			k.probeSays = [2]string{"mkjkj", "super+t\nsuper+w\n"}
			c.edit(&k)
			fs := newFakeShell(t, k.sh, k.js)
			v := sessionMachine(t, fs)
			r := &report{dir: t.TempDir()}
			at := keysAt(t, fs.fm, func() { r.keyd(v, &guest{cid: 3}) })
			got := map[string]bool{}
			for _, x := range r.results {
				if x.name == "keyd" || strings.HasPrefix(x.name, "keyd:") || x.name == shell {
					got[x.name] = x.ok
				}
			}
			if !maps.Equal(got, c.want) {
				t.Errorf("checks %v, want %v: %+v", got, c.want, r.results)
			}
			for i := 1; i < len(at); i++ {
				if gap := at[i] - at[i-1]; gap < 399*time.Millisecond {
					t.Errorf("key %d reached the machine %v after the one before", i+1, gap)
				}
			}
		})
	}
}

// The screen reader's check turns it on, waits for Orca to speak - asking every half second - and
// turns it off, waiting for Orca to end; it passes only when Orca came up speaking through
// espeak-ng and every step answered.
func TestScreenReaderWaitsForOrca(t *testing.T) {
	gs := asLive + `gsettings set org.gnome.desktop.a11y.applications screen-reader-enabled `
	orca := asLive + `systemctl --user -q is-active orca.service`
	for _, c := range []struct {
		name string
		code int
		ok   bool
	}{{"speaks", 0, true}, {"its state unread", 1, false}} {
		t.Run(c.name, func(t *testing.T) {
			on, up, down := false, 0, 0
			newFakeShell(t, func(script, _ string) (string, int) {
				switch {
				case script == gs+"true":
					on, up = true, 0
				case script == gs+"false":
					on, down = false, 0
				case strings.Contains(script, "pgrep -u live -l -f"):
					if up < 3 {
						return "inactive\n", 3
					}
					return "active\nsd_espeak-ng speech-dispatcher \n", c.code
				case strings.HasPrefix(script, orca+" && "):
					if up += map[bool]int{true: 1}[on]; up < 3 {
						return "", 1
					}
				case script == orca:
					if down++; down >= 3 {
						return "", 3
					}
				}
				return "", 0
			}, nil)
			r := &report{dir: t.TempDir()}
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				r.screenReader(&guest{cid: 3})
				if took := time.Since(start); took != 2*time.Second {
					t.Errorf("took %v, want 1 s for Orca to come up at the third ask and 1 s to end at the third", took)
				}
			})
			if x, ok := checkOf(r, "the screen reader speaks"); !ok || x.ok != c.ok {
				t.Errorf("%+v, in the report: %v", x, ok)
			}
		})
	}
}

// construct diagnose passes when its archive holds every section, and what it printed is kept in
// diagnose.txt.
func TestDiagnoseWantsEverySection(t *testing.T) {
	sections := []string{"PCI devices with no driver:", "Errors this boot, by unit:", "Batteries:", "./summary.txt", "./hardware/lspci.txt", "./boot/plot.svg"}
	// The last drops none.
	for drop := range len(sections) + 1 {
		printed := strings.Join(slices.Delete(slices.Clone(sections), drop, min(drop+1, len(sections))), "\n")
		newFakeShell(t, func(script, _ string) (string, int) {
			if !strings.Contains(script, "construct diagnose") {
				return "", 0
			}
			return printed, 0
		}, nil)
		r := &report{dir: t.TempDir()}
		r.diagnose(&guest{cid: 3})
		if x, _ := checkOf(r, "construct diagnose"); x.ok != (drop == len(sections)) {
			t.Errorf("printed %q: %+v", printed, x)
		}
		if b, err := os.ReadFile(filepath.Join(r.dir, "diagnose.txt")); string(b) != printed {
			t.Errorf("diagnose.txt: %q, %v", b, err)
		}
	}
}
