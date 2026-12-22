package main

import (
	"encoding/json"
	"image"
	"net"
	"os"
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

// shellAnswers puts first on PATH an ssh whose nth eval is answered with stages[n], as the shell's
// Eval prints it; a nil stage is a measurement that failed.
func shellAnswers(t *testing.T, stages ...*needle.Stage) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nn=$(cat " + bin + "/n 2>/dev/null || echo 0); n=$((n+1)); echo $n > " + bin + "/n\ncat " + bin + "/answer-$n\n"
	for i, s := range stages {
		printed := "(false, 'Error: no shell')"
		if s != nil {
			inner, _ := json.Marshal(s)
			raw, _ := json.Marshal(string(inner))
			printed = "(true, '" + strings.ReplaceAll(string(raw), `\`, `\\`) + "')"
		}
		if err := os.WriteFile(filepath.Join(bin, "answer-"+string(rune('1'+i))), []byte(printed+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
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
