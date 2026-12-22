package main

import (
	"encoding/json"
	"fmt"
	"image"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/needle"
	"github.com/Construct-Linux/os/internal/pixels"
	"github.com/Construct-Linux/os/internal/qemu"
)

// screenVM is a VM whose QMP answers each screendump by writing img as QEMU would, or refuses it
// when img is nil.
func screenVM(t *testing.T, img image.Image) *qemu.VM {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "qmp")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			dec, enc := json.NewDecoder(c), json.NewEncoder(c)
			_ = enc.Encode(map[string]any{"QMP": map[string]any{}})
			for {
				var m struct {
					Execute   string `json:"execute"`
					Arguments struct {
						Filename string `json:"filename"`
					} `json:"arguments"`
				}
				if dec.Decode(&m) != nil {
					break
				}
				var answer any = map[string]any{"return": map[string]any{}}
				if m.Execute == "screendump" && (img == nil || pixels.WritePNG(m.Arguments.Filename, img) != nil) {
					answer = map[string]any{"error": map[string]any{"desc": "no screen"}}
				}
				_ = enc.Encode(answer)
			}
			c.Close()
		}
	}()
	return qemu.Attach(sock, 3)
}

// shellSays puts first on PATH an ssh whose nth call prints printed[n], as gdbus prints the
// shell's Eval.
func shellSays(t *testing.T, printed ...string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nn=$(cat " + bin + "/n 2>/dev/null || echo 0); n=$((n+1)); echo $n > " + bin + "/n\ncat " + bin + "/answer-$n\n"
	for i, p := range printed {
		if err := os.WriteFile(filepath.Join(bin, fmt.Sprintf("answer-%d", i+1)), []byte(p+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// evalSays is how gdbus prints the shell's Eval answering js: eval's value, JSON. An evalJSON
// body's value is itself JSON in a string.
func evalSays(js string) string {
	return "(true, '" + strings.ReplaceAll(js, `\`, `\\`) + "')"
}

func evalJSONSays(v any) string {
	inner, _ := json.Marshal(v)
	raw, _ := json.Marshal(string(inner))
	return evalSays(string(raw))
}

const evalFails = "(false, 'Error: no shell')"

// shellAnswers is shellSays for measureActors: each stage measured, nil for one that failed.
func shellAnswers(t *testing.T, stages ...*needle.Stage) {
	t.Helper()
	printed := make([]string, len(stages))
	for i, s := range stages {
		printed[i] = evalFails
		if s != nil {
			printed[i] = evalJSONSays(s)
		}
	}
	shellSays(t, printed...)
}

// A view shot is its screenshot and its spec: the screen it was drawn on, its noise in the
// palette's colours and the clock measured before and after, both left out when it moved; lf
// measures the image shot, not the file read again.
func TestShotLook(t *testing.T) {
	shot := solid(64, 40, tG)
	fill(shot, pixels.Rect{X: 0, Y: 0, W: 64, H: 8}, tAccent)
	clock := needle.Rect{X: 2, Y: 1, W: 4, H: 2, Why: "the clock"}
	ticked := clock
	ticked.W = 6
	shellAnswers(t, &needle.Stage{W: 32, H: 20, Scheme: "dark", Actors: []needle.Rect{clock}},
		&needle.Stage{W: 32, H: 20, Scheme: "dark", Actors: []needle.Rect{ticked}})
	l := testLF(t, 2)
	l.r.pal, l.stageW = &l.pal, 32
	l.v, l.g = screenVM(t, shot), &guest{cid: 3}
	l.r.shotLook(l.v, l.g, viewMeta{"shell-x", needle.GroupShell, "a view", []string{"C1"}})

	spec, err := needle.ReadSpec(filepath.Join(l.r.dir, "shell-x.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := (needle.Screen{W: 64, H: 40, Scale: 2, StageW: 32, StageH: 20}); spec.Screen != want || spec.Scheme != "dark" {
		t.Errorf("screen %+v, scheme %q", spec.Screen, spec.Scheme)
	}
	if want := []needle.Rect{{X: 4, Y: 2, W: 12, H: 4, Why: "the clock"}}; !slices.Equal(spec.Actors, want) {
		t.Errorf("actors %+v, want %+v", spec.Actors, want)
	}
	if spec.Noise.PaletteColors != 2 || spec.Noise.Edges == 0 {
		t.Errorf("noise %+v", spec.Noise)
	}
	if res := lastResult(t, l.r); res.name != "look: shell-x actors" || !res.ok {
		t.Errorf("the clock that moved: %+v", res)
	}
	if l.r.views["shell-x"] == nil {
		t.Error("the view's spec is not kept for lf")
	}
	// The file changed after the shot is not what lf measures.
	if err := pixels.WritePNG(filepath.Join(l.r.dir, "shell-x.png"), solid(10, 10, tBlack)); err != nil {
		t.Fatal(err)
	}
	if img, ok := l.img("shell-x"); !ok || img.Bounds().Dx() != 64 || pixels.At(img, 0, 0) != tAccent {
		t.Errorf("lf measured another image than the one shot")
	}
}

// A view whose actors cannot be measured leaves out the top bar's inside and fails a check that
// says so; one that could not be shot is a failure of its own, its spec drawn on no screen, and lf
// reads what the file holds.
func TestShotLookUnmeasured(t *testing.T) {
	shellAnswers(t, &needle.Stage{W: 32, H: 20, Scheme: "light"}, nil)
	r := &report{dir: t.TempDir(), scale: 2}
	r.shotLook(screenVM(t, solid(64, 40, tG)), &guest{cid: 3}, viewMeta{"shell-y", needle.GroupShell, "a view", []string{"C1"}})
	spec, err := needle.ReadSpec(filepath.Join(r.dir, "shell-y.json"), false)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Scheme != "light" || !slices.Equal(spec.Actors, []needle.Rect{needle.BarFallback(64, 2)}) {
		t.Errorf("scheme %q, actors %+v", spec.Scheme, spec.Actors)
	}
	if res := lastResult(t, r); res.name != "look: shell-y actors" || res.ok {
		t.Errorf("actors not measured: %+v", res)
	}

	shellAnswers(t, &needle.Stage{W: 32, H: 20, Scheme: "dark"}, &needle.Stage{W: 32, H: 20, Scheme: "dark"})
	l := testLF(t, 2)
	l.r.shotLook(screenVM(t, nil), &guest{cid: 3}, viewMeta{"shell-z", needle.GroupShell, "a view", []string{"C1"}})
	if res := lastResult(t, l.r); res.name != "screenshot shell-z" || res.ok {
		t.Errorf("a screen not shot: %+v", res)
	}
	if s := l.r.views["shell-z"]; s == nil || s.Screen.W != 0 || s.Noise != (needle.Noise{}) {
		t.Errorf("the spec of a view not shot: %+v", s)
	}
	if err := pixels.WritePNG(filepath.Join(l.r.dir, "shell-z.png"), solid(1280, 800, tG)); err != nil {
		t.Fatal(err)
	}
	if img, ok := l.img("shell-z"); !ok || img.Bounds().Dx() != 1280 {
		t.Error("lf did not read the file of a view the run could not shoot")
	}
}

// A spec that cannot be written is a failure of the view's.
func TestShotLookSpecNotWritten(t *testing.T) {
	shellAnswers(t, &needle.Stage{W: 32, H: 20, Scheme: "dark"}, &needle.Stage{W: 32, H: 20, Scheme: "dark"})
	r := &report{dir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(r.dir, "shell-w.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.shotLook(screenVM(t, solid(64, 40, tG)), &guest{cid: 3}, viewMeta{"shell-w", needle.GroupShell, "a view", []string{"C1"}})
	if res := lastResult(t, r); res.name != "look: shell-w spec" || res.ok {
		t.Errorf("%+v", res)
	}
}

// An app opened is one the shell launched and that has a window, which the run names by its
// title: the app's normal window, lfAppWindow's.
func TestRunApp(t *testing.T) {
	for _, c := range []struct {
		name    string
		printed []string
		ok      bool
		detail  string
	}{
		{"opened", []string{evalSays(`"launched"`), evalJSONSays(2), evalJSONSays("Text Editor")}, true, `window "Text Editor"`},
		{"no window", []string{evalSays(`"launched"`), evalJSONSays(0)}, false, "no window within 0s"},
		{"not installed", []string{evalSays(`"missing"`)}, false, "not installed (no desktop file)"},
		{"no shell", []string{evalFails}, false, "eval: " + evalFails},
	} {
		t.Run(c.name, func(t *testing.T) {
			shellSays(t, c.printed...)
			ok, detail := (&guest{cid: 3}).runApp(app{"org.gnome.TextEditor.desktop", 0})
			if ok != c.ok || detail != c.detail {
				t.Errorf("runApp = %v, %q; want %v, %q", ok, detail, c.ok, c.detail)
			}
		})
	}
}

// An app's window is its first normal one, whatever window it opened since - a popover over it
// is the app's newest: lfAppWindow, in the prelude every measurement runs with, over a shell
// that has such an app.
func TestAppWindowIsTheFirstNormal(t *testing.T) {
	gjs, err := exec.LookPath("gjs")
	if err != nil {
		t.Skip("no gjs")
	}
	shell := `const imports = {gi: {Meta: {WindowType: {NORMAL: 0, POPUP_MENU: 8}}, St: {Side: {}, Corner: {}}, Gio: {}}};
const win = (t, title) => ({get_window_type: () => t, get_title: () => title});
const apps = {editor: [win(8, 'menu'), win(0, 'Text Editor'), win(0, 'second')], menus: [win(8, 'menu')]};
const Shell = {AppSystem: {get_default: () => ({lookup_app: id => apps[id] ? {get_windows: () => apps[id]} : null})}};
`
	js := shell + lfPrelude + `print(JSON.stringify(['editor', 'menus', 'gone'].map(id => lfAppWindow(id)?.get_title() ?? null)));`
	f := filepath.Join(t.TempDir(), "t.js")
	if err := os.WriteFile(f, []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(gjs, f).CombinedOutput()
	if got := strings.TrimSpace(string(out)); err != nil || got != `["Text Editor",null,null]` {
		t.Errorf("lfAppWindow of an editor, an app with only a menu, none: %s (%v)", got, err)
	}
}

// appWindow is the frame of the window lfAppWindow chose; an app with none, or a shell that does
// not answer, has no frame to measure.
func TestAppWindow(t *testing.T) {
	l := testLF(t, 2)
	l.g = &guest{cid: 3}
	shellSays(t, evalJSONSays(map[string]any{"win": pixels.Rect{X: 10, Y: 20, W: 300, H: 200}}), evalJSONSays(map[string]any{"win": nil}), evalFails)
	if r, err := l.appWindow("a.desktop"); err != nil || r != (pixels.Rect{X: 10, Y: 20, W: 300, H: 200}) {
		t.Errorf("a window: %v, %v", r, err)
	}
	if _, err := l.appWindow("a.desktop"); err == nil || err.Error() != "no window" {
		t.Errorf("no window: %v", err)
	}
	if _, err := l.appWindow("a.desktop"); err == nil || err.Error() == "no window" {
		t.Errorf("no shell: %v", err)
	}
}
