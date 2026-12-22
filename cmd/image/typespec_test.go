package main

import (
	"encoding/json"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/Construct-Linux/os/internal/pixels"
)

// What GTK's Wayland backend makes of the keys, and that a setting GTK did not hear fails.
func TestExpectedGtk(t *testing.T) {
	e := expectedGtk("automatic", "slight", "grayscale", "rgb", false)
	if e != (gtkSeen{FontRendering: "automatic", XftHinting: 1, XftHintstyle: "hintslight", XftAntialias: 1, XftRGBA: "none"}) {
		t.Errorf("default: %+v", e)
	}
	if e := expectedGtk("manual", "none", "rgba", "bgr", true); e.XftHinting != 0 || e.XftHintstyle != "hintnone" || e.XftRGBA != "bgr" || !e.HintFontMetrics {
		t.Errorf("manual none rgba: %+v", e)
	}
	if e := expectedGtk("manual", "full", "none", "rgb", false); e.XftAntialias != 0 {
		t.Errorf("no antialiasing: %+v", e)
	}
	seen := e
	seen.XftDPI = 98304
	if !seen.matches(e) {
		t.Error("the DPI is not a rendering setting")
	}
	seen.XftHintstyle = "hintfull"
	if seen.matches(e) {
		t.Error("a hint style GTK did not hear matched")
	}
}

// Every setting has a name, a reason, and a same_as that is another setting's name.
func TestTypeSettings(t *testing.T) {
	names := map[string]bool{}
	for _, s := range typeSettings {
		if s.Name == "" || s.Why == "" || names[s.Name] {
			t.Errorf("setting %+v", s)
		}
		names[s.Name] = true
	}
	for _, s := range typeSettings {
		if s.Same != "" && !names[s.Same] {
			t.Errorf("%s is the same as %q, which is no setting", s.Name, s.Same)
		}
	}
	if typeSettings[0].Name != "default" || len(typeSettings[0].values()[0]) != 0 {
		t.Error("the first setting must be the image's own: the type-specimen view")
	}
}

// A line's bounds in the window, on the stage at the window's frame, k physical pixels each, out
// to whole pixels.
func TestItemRect(t *testing.T) {
	it := specimenItem{X: 16, Y: 10.5, W: 100.25, H: 14}
	if r := itemRect(pixels.Rect{X: 0, Y: 0, W: 1440, H: 900}, it, 2); r != image.Rect(32, 21, 233, 49) {
		t.Errorf("%v", r)
	}
	if r := itemRect(pixels.Rect{X: 5, Y: 7, W: 100, H: 100}, it, 1); r != image.Rect(21, 17, 122, 32) {
		t.Errorf("framed %v", r)
	}
}

func TestPixelsDiffer(t *testing.T) {
	x, y := solid(20, 20, tInk), solid(20, 20, tInk)
	y.SetNRGBA(3, 3, tAccent)
	y.SetNRGBA(15, 15, tAccent)
	if n := pixelsDiffer(x, y, image.Rect(0, 0, 5, 5), 2); n != 1 {
		t.Errorf("differ %d", n)
	}
}

// The page: its tables, a crop for each line, and one image pixel to one device pixel.
func TestTypePage(t *testing.T) {
	row := typeRow{Setting: "default", Theme: "dark", Family: "sans", Weight: 400, Size: 9,
		Stems: pixels.StemStats{Edge: 0.8, Peak: 1}, Crop: "type/crops/default/dark-sans-400-9.png"}
	rep := typeReport{Screen: "2880x1800", Scale: 2, Settings: typeSettings[:1], Rows: []typeRow{row},
		Shell: []typeShell{{Setting: "default", Item: "top bar clock", Crop: "type/crops/default/shell-top bar clock.png"}},
		Same:  []typeSame{{Setting: "auto-none", Same: "default", Differ: 3}}}
	p := typePage(rep)
	for _, want := range []string{"<title>Type matrix</title>", "dark-sans-400-9.png", "devicePixelRatio", `class="bad">3<`, "top bar clock", "Adwaita Sans · 400 · 9 pt"} {
		if !strings.Contains(p, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if s := summarize(rep.Rows, "default", "dark", func(int) bool { return true }); s.N != 1 || s.Edge != 0.8 {
		t.Errorf("summary %+v", s)
	}
	if s := summarize(rep.Rows, "default", "light", func(int) bool { return true }); s.N != 0 {
		t.Errorf("light summary %+v", s)
	}
}

var (
	tTypeFG = color.NRGBA{0xE6, 0xED, 0xF2, 255}
	tTypeBG = color.NRGBA{0x17, 0x20, 0x28, 255}
)

// ink draws the rectangle [x0,x1) x [y0,y1), in fractional pixels, with each pixel covered by
// exactly the area inside it: a renderer's antialiasing without its rounding.
func ink(img *image.NRGBA, x0, y0, x1, y1 float64) {
	for y := int(math.Floor(y0)); y < int(math.Ceil(y1)); y++ {
		for x := int(math.Floor(x0)); x < int(math.Ceil(x1)); x++ {
			a := (math.Min(x1, float64(x+1)) - math.Max(x0, float64(x))) * (math.Min(y1, float64(y+1)) - math.Max(y0, float64(y)))
			blendAt(img, x, y, tTypeFG, a)
		}
	}
}

func near64(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// measureSpecimen measures and crops each row it was told of, and leaves the pangram alone.
func TestMeasureSpecimen(t *testing.T) {
	img := solid(400, 100, tTypeBG)
	ink(img, 20, 20, 23, 40)   // l
	ink(img, 30, 20, 33, 40)   // l
	ink(img, 40, 20, 43, 40)   // I
	ink(img, 50, 20, 53, 40)   // I
	ink(img, 250, 26, 256, 40) // x
	ink(img, 265, 26, 271, 40) // z
	fg, bg := pixels.Hex(tTypeFG), pixels.Hex(tTypeBG)
	item := func(kind string, x float64) specimenItem {
		return specimenItem{Theme: "dark", FG: fg, BG: bg, Family: "sans", Weight: 400, Size: 9, Kind: kind, X: x, Y: 8, W: 90, H: 20}
	}
	run := specimenRun{Items: []specimenItem{item("stems", 5), item("align", 120), item("word", 150), item("pangram", 0)}}
	dir := t.TempDir()
	rows, err := measureSpecimen(img, run, pixels.Rect{}, 2, "default", dir)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	r := rows[0]
	if !near64(r.Stems.Peak, 1, 0.01) || r.Stems.Stems != 4 || r.Align.Glyphs != 2 || r.Align.BaseJitter > 1e-6 {
		t.Errorf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "crops", "default", "dark-sans-400-9.png")); err != nil {
		t.Error(err)
	}
}

// typeGuest is a guest the type matrix runs in: its interface keys as they were last set, GTK's
// specimen as specimen says it ran under them, and every Eval in the shell answered with a stage,
// a window and a date menu at once. The specimen's settings are what GTK makes of the keys
// (expectedGtk) unless specimen says otherwise.
func typeGuest(t *testing.T, specimen func(keys map[string]string) string) {
	t.Helper()
	var mu sync.Mutex
	keys := map[string]string{"font-rendering": "automatic", "font-hinting": "slight", "font-antialiasing": "grayscale", "font-rgba-order": "rgb"}
	set := regexp.MustCompile(`gsettings set org\.gnome\.desktop\.interface (\S+) ['"]'?([^'"]*)'?['"]`)
	get := regexp.MustCompile(`gsettings get org\.gnome\.desktop\.interface (\S+)$`)
	inner, err := json.Marshal(`{"X":0,"Y":0,"W":640,"H":400,"scheme":"dark","actors":[],"clock":null,"labels":[],"days":[]}`)
	must(t, err)
	eval := "(true, '" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(string(inner)) + "')\n"
	newFakeVM(t, func(script string) (string, int) {
		mu.Lock()
		defer mu.Unlock()
		if m := set.FindStringSubmatch(script); m != nil {
			keys[m[1]] = m[2]
		}
		switch m := get.FindStringSubmatch(script); {
		case m != nil:
			return "'" + keys[m[1]] + "'\n", 0
		case strings.Contains(script, "org.gnome.Shell.Eval"):
			return eval, 0
		case strings.Contains(script, apkDB):
			return "gtk-4 4.24.0-r0; ", 0
		case strings.Contains(script, "cat "+typeDir+"/specimen.json"):
			return specimen(keys), 0
		}
		return "", 0
	})
}

// specimenSaid is specimen.json as GTK's specimen writes it, under keys: seen, unless set, is
// what GTK makes of them, and lines are its lines, none when false.
func specimenSaid(keys map[string]string, seen *gtkSeen, lines bool) string {
	run := specimenRun{Fullscreen: true, Fonts: map[string]string{"sans-serif": "Adwaita Sans"}}
	run.Settings = expectedGtk(keys["font-rendering"], keys["font-hinting"], keys["font-antialiasing"], keys["font-rgba-order"], false)
	if seen != nil {
		run.Settings = *seen
	}
	if lines {
		for i, kind := range []string{"stems", "align", "word"} {
			run.Items = append(run.Items, specimenItem{Theme: "dark", FG: "#E6EDF2", BG: "#0B1116", Family: "Adwaita Sans", Weight: 400, Size: 11,
				Kind: kind, X: 10, Y: float64(10 + 30*i), W: 120, H: 20})
		}
	}
	b, _ := json.Marshal(run)
	return string(b)
}

// The matrix takes the specimen under each setting and passes a setting only when GTK saw what it
// was told and its lines were measured; the image's own rendering is the type-specimen view, a
// setting GTK's source says draws as another is compared with it, and type.json and type.html say
// it all. With no line measured under any setting the matrix fails.
func TestTypeMatrix(t *testing.T) {
	settings := typeSettings
	t.Cleanup(func() { typeSettings = settings })
	typeSettings = []typeSetting{
		{Name: "default"},
		{Name: "unheard", Rendering: "manual", Hinting: "full", Antialias: "grayscale"},
		{Name: "unmeasured", Rendering: "manual", Hinting: "none", Antialias: "grayscale"},
		{Name: "like-default", Rendering: "automatic", Hinting: "full", Antialias: "rgba", Same: "default"},
		{Name: "unread", Rendering: "manual", Hinting: "slight", Antialias: "grayscale", Same: "default"},
	}
	typeGuest(t, func(keys map[string]string) string {
		switch keys["font-hinting"] + " " + keys["font-rendering"] {
		case "full manual":
			return specimenSaid(keys, &gtkSeen{FontRendering: "automatic"}, true)
		case "none manual":
			return specimenSaid(keys, nil, false)
		case "slight manual":
			return "{"
		}
		return specimenSaid(keys, nil, true)
	})
	v := lfScreen(t, func() image.Image { return solid(640, 400, tInk) })
	l := testLF(t, 1)
	r := l.r
	synctest.Test(t, func(t *testing.T) { r.typeMatrix(v, &guest{cid: 3}, l) })
	for name, ok := range map[string]bool{"type: default": true, "type: unheard": false, "type: unmeasured": false, "type: like-default": true, "type: unread": false, "type: matrix": true} {
		if res := resultNamed(t, r, name); res.ok != ok {
			t.Errorf("%s: %+v, want ok %v", name, res, ok)
		}
	}
	for _, res := range r.results {
		if strings.HasPrefix(res.name, "type: shell") && !res.ok {
			t.Errorf("%s: %+v", res.name, res)
		}
	}
	for _, f := range []string{"type-specimen.png", "type-specimen.json", "type/unheard.png", "type/like-default.png", "type.html"} {
		if _, err := os.Stat(filepath.Join(r.dir, f)); err != nil {
			t.Errorf("no %s: %v", f, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(r.dir, "type.json"))
	must(t, err)
	var rep typeReport
	must(t, json.Unmarshal(b, &rep))
	if len(rep.Same) != 1 || rep.Same[0].Setting != "like-default" || rep.Same[0].Same != "default" || rep.Same[0].Differ != 0 {
		t.Errorf("type.json compares %+v, want like-default with default, alike", rep.Same)
	}
	if len(rep.Rows) != 3 || rep.Packages != "gtk-4 4.24.0-r0;" || rep.Screen != "640x400" {
		t.Errorf("type.json: %d rows, packages %q, screen %q; want the 3 rows of default, unheard and like-default on 640x400", len(rep.Rows), rep.Packages, rep.Screen)
	}

	typeSettings = []typeSetting{{Name: "default"}}
	typeGuest(t, func(keys map[string]string) string { return specimenSaid(keys, nil, false) })
	l = testLF(t, 1)
	synctest.Test(t, func(t *testing.T) { l.r.typeMatrix(v, &guest{cid: 3}, l) })
	if res := resultNamed(t, l.r, "type: matrix"); res.ok {
		t.Errorf("no line measured passed: %+v", res)
	}
}
