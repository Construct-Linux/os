package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// keepLast makes dir a run's own, empty, and keeps the last run's as dir.prev, which it answers:
// a build's boot, shell startup and rest are read against the last one's (AGENTS.md), and the one
// before that is gone.
func keepLast(dir string) (string, error) {
	prev := dir + ".prev"
	if err := os.RemoveAll(prev); err != nil {
		return "", err
	}
	if err := os.Rename(dir, prev); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return prev, os.MkdirAll(dir, 0o755)
}

// runMeasure is a number a run's files say, read from one of them; ok is false when the file does
// not say it.
type runMeasure struct {
	name, file, unit string
	read             func(text string) (float64, bool)
}

// runMeasures are what compareRuns compares: the boot (boot.txt, systemd-analyze time), the shell's
// startup (shell-startup.txt's first line, shellStart.text) and the shell at rest (idle.txt's
// first line, idleScript's).
var runMeasures = []runMeasure{
	{"the boot", "boot.txt", "s", func(s string) (float64, bool) {
		_, total, ok := strings.Cut(firstLine(s), " = ")
		if !strings.HasPrefix(s, "Startup finished in ") || !ok {
			return 0, false
		}
		return systemdSeconds(total)
	}},
	{"graphical.target", "boot.txt", "s", func(s string) (float64, bool) {
		for _, line := range strings.Split(s, "\n") {
			if after, ok := strings.CutPrefix(line, "graphical.target reached after "); ok {
				return systemdSeconds(strings.TrimSuffix(after, " in userspace."))
			}
		}
		return 0, false
	}},
	{"the shell's startup", "shell-startup.txt", "s", shellStartSeconds(2)},
	{"the shell to its last extension", "shell-startup.txt", "s", shellStartSeconds(4)},
	{"the shell's CPU at rest", "idle.txt", "%", idleShell(0)},
	{"the shell's runs at rest", "idle.txt", "/s", idleShell(1)},
}

// systemdSeconds reads a systemd time span ("1min 9.818s", "856ms") as seconds.
func systemdSeconds(span string) (float64, bool) {
	d, err := time.ParseDuration(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(span), " ", ""), "min", "m"))
	return d.Seconds(), err == nil
}

var decimal = regexp.MustCompile(`[0-9]+\.[0-9]+`)

// shellStartSeconds reads the i-th number of shell-startup.txt's first line: the unit's start, the
// startup's completion and its seconds, the last extension's load and its seconds.
func shellStartSeconds(i int) func(string) (float64, bool) {
	return func(s string) (float64, bool) {
		n := decimal.FindAllString(firstLine(s), -1)
		if len(n) != 5 {
			return 0, false
		}
		f, err := strconv.ParseFloat(n[i], 64)
		return f, err == nil
	}
}

// idleShell reads the shell's CPU share (0) or its runs a second (1) from idle.txt's first line,
// when that line is the shell's.
func idleShell(i int) func(string) (float64, bool) {
	return func(s string) (float64, bool) {
		line := firstLine(s)
		var share, runs float64
		if !strings.Contains(line, " gnome-shell[") {
			return 0, false
		}
		if _, err := fmt.Sscanf(line, "%f%% %f/s", &share, &runs); err != nil {
			return 0, false
		}
		return []float64{share, runs}[i], true
	}
}

// compareRuns says how each of runMeasures moved from the run in prev to the run in cur, those
// both runs' files say; nothing when there are none.
func compareRuns(prev, cur string) string {
	var b strings.Builder
	for _, m := range runMeasures {
		was, ok1 := readMeasure(m, prev)
		now, ok2 := readMeasure(m, cur)
		if ok1 && ok2 {
			fmt.Fprintf(&b, "  %s: %.2f %s, the last run's %.2f %s (%+.2f)\n", m.name, now, m.unit, was, m.unit, now-was)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "Against the last run, in " + prev + ":\n" + b.String()
}

func readMeasure(m runMeasure, dir string) (float64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, m.file))
	if err != nil {
		return 0, false
	}
	return m.read(string(b))
}
