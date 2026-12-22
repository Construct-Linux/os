package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Construct-Linux/os/internal/harness"
	"github.com/Construct-Linux/os/internal/qemu"
)

// The themes reach the guest as built: their files, directories and links, named from the
// build's top.
func TestTarGz(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Dark", "gtk-4.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dark", "gtk-4.0", "gtk.css"), []byte("a{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Dark", filepath.Join(dir, "Default")); err != nil {
		t.Fatal(err)
	}
	enc, err := tarGz(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		got[h.Name] = string(rune(h.Typeflag)) + h.Linkname + string(body)
	}
	want := map[string]string{
		"Dark/":                string(rune(tar.TypeDir)),
		"Dark/gtk-4.0/":        string(rune(tar.TypeDir)),
		"Dark/gtk-4.0/gtk.css": string(rune(tar.TypeReg)) + "a{}",
		"Default":              string(rune(tar.TypeSymlink)) + "Dark",
	}
	if len(got) != len(want) {
		t.Errorf("entries %q, want %q", got, want)
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: %q, want %q", n, got[n], w)
		}
	}
}

// A dev-up killed hard leaves its vm.json: no dev-up holds the directory any more, so the machine
// is gone, and dev-down says so and clears it rather than failing to reach its QMP socket. While a
// dev-up holds it, dev-down asks its machine to stop.
func TestDevDownAfterADevUpWasKilled(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vm := []byte(`{"cid": 4, "qmp": "` + filepath.Join(devDir, "qmp.sock") + `", "scale": 2}`)
	if err := os.WriteFile(devState, vm, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devDown(nil); err == nil || !strings.Contains(err.Error(), "no machine up") {
		t.Errorf("dev-down after a killed dev-up: %v", err)
	}
	if _, err := os.Stat(devState); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the killed dev-up's %s is left: %v", devState, err)
	}
	up, err := qemu.LockDir(devDir)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Unlock()
	if err := os.WriteFile(devState, vm, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := devDown(nil); err == nil || strings.Contains(err.Error(), "no machine up") || !strings.Contains(err.Error(), "qmp.sock") {
		t.Errorf("dev-down with a dev-up running asked no machine: %v", err)
	}
}

// devSession is dev-up's machine coming up: its sshd answers from the third ask, GNOME Shell has
// started up from the third, the installer has its window open from the third look, and gdctl
// sets the scale asked. later, when false, has each answer so from the first.
type devSession struct {
	later                      bool
	answered, started, look    int
	idle, scaled, open, closed bool
}

func (s *devSession) by(n *int) bool {
	*n++
	return !s.later || *n >= 3
}

func (s *devSession) sh(script, _ string) (string, int) {
	switch {
	case script == "true":
		if !s.by(&s.answered) {
			return connectionRefused, 255
		}
	case strings.Contains(script, "idle-delay 0"):
		s.idle = true
	case strings.Contains(script, "gdctl set"):
		s.scaled = strings.Contains(script, "--scale 2 ")
		return "Monitor Virtual-1\n  Scale: 2\nactive\n", 0
	}
	return "", 0
}

func (s *devSession) js(src string) (any, bool) {
	switch {
	case strings.Contains(src, "_startingUp === false"):
		return s.by(&s.started), true
	case strings.Contains(src, installerWindows+".length"):
		s.open = s.by(&s.look)
		return map[bool]int{true: 1}[s.open], true
	case strings.Contains(src, installerWindows+".forEach(w => w.delete("):
		s.closed = s.open
		return true, true
	case strings.Contains(src, "[global.stage.width, global.stage.height]"):
		return [2]int{1440, 900}, true
	}
	return nil, false
}

// devUpMachine is the checkout dev-up runs in, with a USB disk to boot, and its session.
func devUpMachine(t *testing.T, later bool) (*devSession, *fakeShell) {
	t.Helper()
	t.Chdir(t.TempDir())
	fakeFirmware(t)
	writeFile(t, filepath.Join(out, "usb", "disk.raw"), []byte("the image"))
	s := &devSession{later: later}
	return s, newFakeShell(t, s.sh, s.js)
}

// dev-up waits for its machine as long as one coming up takes - its sshd, GNOME Shell, the
// installer it closes - sets the session as the harness does, and ends as its machine does,
// leaving nothing that says it is up.
func TestDevUpWaitsForItsMachine(t *testing.T) {
	s, fs := devUpMachine(t, true)
	// os/signal starts watching for signals at the first Notify, which a bubble would hold.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt, syscall.SIGTERM)
	synctest.Test(t, func(t *testing.T) {
		if err := devUp(nil); err != nil {
			t.Error(err)
		}
	})
	fs.fm.mu.Lock()
	defer fs.fm.mu.Unlock()
	if !s.idle || !s.closed || !s.scaled {
		t.Errorf("blanking off: %v, the installer closed: %v, the session at 200%%: %v", s.idle, s.closed, s.scaled)
	}
	if _, err := os.Stat(devState); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dev-up whose machine ended left %s: %v", devState, err)
	}
}

// While dev-up runs, its vm.json says where its machine answers, and dev-down ends it.
func TestDevUpRunsUntilDevDown(t *testing.T) {
	_, fs := devUpMachine(t, false)
	qemuRuns(t)
	up := make(chan error, 1)
	go func() { up <- devUp(nil) }()
	var vm devVM
	if !until(30*time.Second, 50*time.Millisecond, func() bool {
		b, err := os.ReadFile(devState)
		return err == nil && json.Unmarshal(b, &vm) == nil
	}) {
		t.Fatalf("dev-up never said where its machine answers: %v", <-up)
	}
	if want := (devVM{CID: devCID, QMP: filepath.Join(devDir, "qmp.sock"), Scale: 2}); vm != want {
		t.Errorf("vm.json says %+v, want %+v", vm, want)
	}
	if err := devDown(nil); err != nil {
		t.Errorf("dev-down: %v", err)
	}
	select {
	case err := <-up:
		if err != nil {
			t.Errorf("dev-up: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("dev-up ran on after dev-down")
	}
	if _, err := os.Stat(devState); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dev-up left %s after dev-down: %v", devState, err)
	}
	if len(fs.fm.qemus(t, 1)) != 1 {
		t.Error("dev-up started no machine")
	}
}

// devMachine holds _output/dev as a dev-up does, with its vm.json: the machine theme-dev and
// type-dev work in, whose screen no QMP socket shows.
func devMachine(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	up, err := qemu.LockDir(devDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = up.Unlock() })
	writeFile(t, devState, []byte(`{"cid": 3, "qmp": "`+filepath.Join(devDir, "qmp.sock")+`", "scale": 2}`))
}

// reportHas is what report.txt in dir says of each check named, PASS or FAIL, and "" for one it
// does not name.
func reportHas(t *testing.T, dir string, names ...string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "report.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		for _, n := range names {
			if mark, ok := strings.CutSuffix(strings.SplitN(line, ": ", 2)[0], " "+n); ok {
				got[n] = mark
			}
		}
	}
	return got
}

// theme-dev builds the Orchis checkout in the pinned Wolfi image, puts the themes it built in the
// machine and loads its shell theme there, and takes the views with the clock set: the shell's,
// and with -only what it names besides, over Vitals' readings held still.
func TestThemeDevPutsTheBuildInTheMachine(t *testing.T) {
	for _, only := range []string{"", "panel:wifi"} {
		t.Run(only, func(t *testing.T) {
			devMachine(t)
			t.Setenv("WOLFI_BASE_IMAGE", "wolfi-base@sha256:pinned")
			// docker builds what install.sh would into the directory mounted at /out, saying which
			// image it ran.
			bin := t.TempDir()
			docker := "#!/bin/sh\nfor a; do case $a in *:/out) o=${a%:/out};; wolfi-base*) image=$a;; esac; done\n" +
				"mkdir -p \"$o/Orchis-Construct-Dark/gnome-shell\" && echo \"$image\" > \"$o/Orchis-Construct-Dark/gnome-shell/gnome-shell.css\"\n"
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
				t.Fatal(err)
			}
			var themes, loaded string
			clock, held := false, false
			fs := newFakeShell(t, func(script, stdin string) (string, int) {
				switch {
				case strings.HasPrefix(script, "base64 -d | "):
					themes = untarred(t, stdin)
				case strings.Contains(script, "timedatectl set-time"):
					clock = true
				}
				return "", 0
			}, func(src string) (any, bool) {
				switch {
				case strings.Contains(src, "Main.setThemeStylesheet("):
					loaded = src
					return true, true
				case strings.Contains(src, "v._destroyTimer()"):
					held = true
					return 3, true
				case strings.Contains(src, "get_windows().length"):
					return 0, true
				}
				// What the views wait for comes at once; what they measure is not there.
				return true, !strings.Contains(src, "JSON.stringify(x ?? null)")
			})
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			synctest.Test(t, func(t *testing.T) {
				_ = themeDev([]string{"-orchis", t.TempDir(), "-only", only})
			})
			fs.fm.mu.Lock()
			defer fs.fm.mu.Unlock()
			if themes != "Orchis-Construct-Dark/gnome-shell/gnome-shell.css: wolfi-base@sha256:pinned\n" {
				t.Errorf("the machine got the themes %q", themes)
			}
			if !strings.Contains(loaded, liveThemes+"/Orchis-Construct-Dark/gnome-shell/gnome-shell.css") {
				t.Errorf("GNOME Shell loaded %q", loaded)
			}
			got := reportHas(t, harness.TestDir, "views' clock", "views' readings", "panel:wifi")
			want := map[string]string{}
			if only != "" {
				want["panel:wifi"] = "FAIL"
			}
			if !clock || held != (only != "") || !maps.Equal(got, want) {
				t.Errorf("the clock set: %v, the readings held: %v, the report: %v, want %v", clock, held, got, want)
			}
		})
	}
}

// untarred is what the base64 of a gzip'd tar holds: each regular file's name and contents.
func untarred(t *testing.T, enc string) string {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return err.Error()
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag == tar.TypeReg {
			body, _ := io.ReadAll(tr)
			fmt.Fprintf(&b, "%s: %s", h.Name, body)
		}
	}
	return b.String()
}

// type-dev takes the type matrix in dev-up's machine in place of the last run's, and leaves every
// other view of it.
func TestTypeDevReplacesTheTypeOnly(t *testing.T) {
	devMachine(t)
	files := []string{"type.html", "type.json", "type/old.png", "shell-overview.png"}
	for _, f := range files {
		writeFile(t, filepath.Join(harness.TestDir, f), []byte("the last run's"))
	}
	newFakeShell(t, nil, nil)
	synctest.Test(t, func(t *testing.T) { _ = typeDev(nil) })
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(harness.TestDir, f))
		if kept := string(b) == "the last run's"; kept != (f == "shell-overview.png") {
			t.Errorf("%s kept: %v", f, kept)
		}
	}
	if _, err := os.Stat(filepath.Join(harness.TestDir, "report.txt")); err != nil {
		t.Errorf("no report: %v", err)
	}
}
