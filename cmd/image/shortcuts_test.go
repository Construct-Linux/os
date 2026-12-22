package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

// GSettings' keybindings with Super, as gnomeBindingsScript lists them, by the chord each binds:
// every accelerator of a key, all of its modifiers, and every key that binds the same chord.
func TestSuperBindings(t *testing.T) {
	got := superBindings(strings.Join([]string{
		"org.gnome.shell.keybindings toggle-message-tray ['<Super>v', '<Super>m']",
		"org.gnome.shell.keybindings toggle-overview ['<Super>s']",
		"org.gnome.desktop.wm.keybindings switch-input-source ['<Super>space', '<Alt>F1']",
		"org.gnome.mutter.keybindings switch-monitor ['<Super>space']",
		"org.gnome.desktop.wm.keybindings move-to-workspace-last ['<Shift><Super>t']",
		"'<Super>x'",
	}, "\n"))
	want := map[string]string{
		"super+v":       "shell.keybindings toggle-message-tray",
		"super+m":       "shell.keybindings toggle-message-tray",
		"super+s":       "shell.keybindings toggle-overview",
		"super+space":   "desktop.wm.keybindings switch-input-source, mutter.keybindings switch-monitor",
		"shift+super+t": "desktop.wm.keybindings move-to-workspace-last",
	}
	if !maps.Equal(got, want) {
		t.Errorf("superBindings = %v, want %v", got, want)
	}
}

// shortcutsAnswers is a session the shortcuts matrix runs in: a probe starts, at its nth start,
// when starts says so, and its window closes at Super+W and Super+Q, as an application's does.
type shortcutsAnswers struct {
	e      *evalGuest
	starts map[string]func(n int) bool
	// spawned counts each target's starts asked for, by target name.
	spawned map[string]int
	// cur is the target last started, and seq its window's stable sequence, 0 once it closed.
	cur     shortcutTarget
	seq     int
	next    int
	pressed int
}

var seqRe = regexp.MustCompile(`=== (\d+)`)

func (s *shortcutsAnswers) answer(script, js string) (string, int) {
	// A chord closes the probe's window by the time the shell is next asked.
	for ; s.pressed < len(s.e.keys); s.pressed++ {
		if k := s.e.keys[s.pressed]; slices.Equal(k, []string{"meta_l", "w"}) || slices.Equal(k, []string{"meta_l", "q"}) {
			s.seq = 0
		}
	}
	asked := -1
	if m := seqRe.FindStringSubmatch(js); m != nil {
		asked, _ = strconv.Atoi(m[1])
	}
	alive := s.seq != 0 && asked == s.seq
	switch {
	case script == `cat /etc/keyd/default.conf`:
		return "[ids]\n*\n[meta]\nc = C-insert\n", 0
	case script == gnomeBindingsScript:
		return "org.gnome.shell.keybindings toggle-message-tray ['<Super>v']\n", 0
	case script == `pgrep -c -u live -x bash`:
		return "1\n", 0
	case strings.Contains(js, "GLib.spawn_command_line_async("):
		for _, t := range shortcutTargets {
			if strings.Contains(js, strconv.Quote(t.spawn)) {
				s.spawned[t.name]++
				if !s.starts[t.name](s.spawned[t.name]) {
					return "(false, 'GLib.SpawnError: no such program')\n", 0
				}
				s.next++
				s.cur, s.seq = t, s.next
			}
		}
	case strings.Contains(js, "?.get_stable_sequence() ?? 0"):
		if strings.Contains(js, strconv.Quote(s.cur.mark)) {
			return evalReturns(s.seq), 0
		}
		return evalReturns(0), 0
	case strings.Contains(js, "return w.has_focus();"):
		return evalReturns(alive), 0
	case strings.Contains(js, "focusTarget:"):
		var windows []int
		if s.seq != 0 {
			windows = []int{s.seq}
		}
		title := ""
		if alive {
			title = "{" + s.cur.mark + `, "v": "abc", "k": []}`
		}
		return evalReturns(map[string]any{"alive": alive, "title": title, "focus": title, "focusTarget": alive,
			"windows": windows, "clip": seedClip, "prim": "abc"}), 0
	case strings.Contains(js, "get_windows().length"):
		return evalReturns(0), 0
	}
	return evalPrints("true"), 0
}

// The matrix presses every chord in every target that starts, a chord a target skips said so in
// its cell: a target the chord closed is started again for the next, and a target that does not
// start, or start again, says why where its cells would be. A target that did not start fails it.
func TestShortcutsMatrix(t *testing.T) {
	s := &shortcutsAnswers{spawned: map[string]int{}, starts: map[string]func(int) bool{
		"GTK 4":   func(int) bool { return true },
		"Ghostty": func(int) bool { return false },
		"Firefox": func(n int) bool { return n == 1 },
	}}
	s.e = newEvalGuest(t, s.answer)
	r := &report{dir: t.TempDir()}
	synctest.Test(t, func(t *testing.T) { r.shortcuts(s.e.v, s.e.g) })

	if want := map[string]int{"GTK 4": 2, "Ghostty": 1, "Firefox": 2}; !maps.Equal(s.spawned, want) {
		t.Errorf("probes started %v, want %v: once, and again after Super+W closed one", s.spawned, want)
	}
	x, ok := checkOf(r, "shortcuts matrix")
	if want := fmt.Sprintf("%d chords in 2 targets", len(shortcutChords)); !ok || x.ok || !strings.HasPrefix(x.detail, want) {
		t.Errorf("the matrix with a target that did not start: %+v, want a failure, %q", x, want)
	}
	b, err := os.ReadFile(filepath.Join(r.dir, "shortcuts.txt"))
	if err != nil {
		t.Fatal(err)
	}
	const closed = "the probe's page or field is not in front; its window closed"
	const again = "the probe did not start again: eval: (false, 'GLib.SpawnError: no such program')"
	for _, want := range []string{
		"| Super+V | - | shell.keybindings toggle-message-tray | nothing reached it | - | nothing reached it |",
		"| Super+C | C-insert | - | nothing reached it | - | nothing reached it |",
		"| Ctrl+Shift+C | - | - | nothing reached it | - | not pressed: opens the inspector, which keeps the focus from every chord after |",
		"| Super+W | - | - | " + closed + " | - | " + closed + " |",
		"| Super+Q | - | - | " + closed + " | - | " + again + " |",
		"Ghostty did not start: eval: (false, 'GLib.SpawnError: no such program')",
	} {
		if !strings.Contains(string(b), want+"\n") {
			t.Errorf("shortcuts.txt has no line %q:\n%s", want, b)
		}
	}
	var cells []shortcutCell
	if js, err := os.ReadFile(filepath.Join(r.dir, "shortcuts.json")); err != nil || json.Unmarshal(js, &cells) != nil {
		t.Fatalf("shortcuts.json: %v", err)
	}
	if n := 2 * len(shortcutChords); len(cells) != n {
		t.Errorf("%d cells, want %d: every chord in each of the two targets that started", len(cells), n)
	}
}
