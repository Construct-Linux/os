package main

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Construct-Linux/os/internal/pixels"
	"github.com/Construct-Linux/os/internal/qemu"
)

// filmRGBA is img as the film reads a frame: QEMU's screen, decoded.
func filmRGBA(img *image.NRGBA) *image.RGBA {
	out := image.NewRGBA(img.Bounds())
	copy(out.Pix, img.Pix)
	return out
}

// The black is what is at most 2 on every channel; a ground's tolerance holds on green as on red
// and blue; systemd-boot's bar is a run of filmMenuRun pixels of one grey, from 0x60 to 0xE0 with
// its channels up to 2 apart, and a gradient of greys is no bar.
func TestFilmStatsEdges(t *testing.T) {
	half := solid(400, 200, color.NRGBA{2, 2, 2, 255})
	fill(half, pixels.Rect{X: 0, Y: 0, W: 400, H: 100}, color.NRGBA{3, 3, 3, 255})
	if f := filmStats(filmRGBA(half)); f.black != 0.5 {
		t.Errorf("half of it black: %v black", f.black)
	}
	for _, c := range []struct {
		c   color.NRGBA
		hex string
	}{{color.NRGBA{0x11, 0x16, 0x1E, 255}, "#11181E"}, {color.NRGBA{0x28, 0x2A, 0x28, 255}, "#282828"}} {
		ground := solid(400, 200, tBlack)
		fill(ground, pixels.Rect{X: 0, Y: 0, W: 400, H: 120}, c.c)
		if f := filmStats(filmRGBA(ground)); math.Abs(f.cover-0.6) > 1e-9 || f.coverHex != c.hex {
			t.Errorf("%s: %+v", pixels.Hex(c.c), f)
		}
	}
	for _, c := range []struct {
		grey  color.NRGBA
		width int
		menu  bool
	}{
		{color.NRGBA{0x60, 0x62, 0x64, 255}, filmMenuRun, true},
		{color.NRGBA{0xE0, 0xDE, 0xDC, 255}, filmMenuRun, true},
		{color.NRGBA{0x98, 0x98, 0x98, 255}, filmMenuRun - 1, false},
	} {
		bar := solid(400, 200, tBlack)
		fill(bar, pixels.Rect{X: 100, Y: 90, W: c.width, H: 16}, c.grey)
		if f := filmStats(filmRGBA(bar)); f.menu != c.menu {
			t.Errorf("a bar of %s %d wide: menu %v", pixels.Hex(c.grey), c.width, f.menu)
		}
	}
	gradient := solid(400, 200, tBlack)
	for x := range 0xE0 - 0x60 + 1 {
		v := uint8(0x60 + x)
		fill(gradient, pixels.Rect{X: 100 + x, Y: 90, W: 1, H: 16}, color.NRGBA{v, v, v, 255})
	}
	if f := filmStats(filmRGBA(gradient)); f.menu {
		t.Error("a gradient of greys read as the menu's bar")
	}
}

// filmPPM is img as QEMU's screendump writes it.
func filmPPM(img *image.NRGBA) []byte {
	b := img.Bounds()
	out := fmt.Appendf(nil, "P6\n%d %d\n255\n", b.Dx(), b.Dy())
	for i := 0; i < len(img.Pix); i += 4 {
		out = append(out, img.Pix[i:i+3]...)
	}
	return out
}

// The film asks for its frames in order, each at a path of its own, counts those it cannot read,
// and keeps as PNGs the first menu, the first of Plymouth's frames, the frame a wrong ground covers
// most once Plymouth has started (the first of equals), and the last. Each frame here is a width of
// its own, which says which it was.
func TestFilmKeepsTheFramesWorthLookingAt(t *testing.T) {
	frame := func(w int, draw func(*image.NRGBA)) []byte {
		img := solid(w, 200, tBlack)
		draw(img)
		return filmPPM(img)
	}
	ground := func(rows int) func(*image.NRGBA) {
		return func(img *image.NRGBA) {
			fill(img, pixels.Rect{X: 0, Y: 0, W: img.Bounds().Dx(), H: rows}, color.NRGBA{0x28, 0x28, 0x28, 255})
		}
	}
	menu := func(img *image.NRGBA) {
		fill(img, pixels.Rect{X: 100, Y: 90, W: 200, H: 16}, color.NRGBA{0x98, 0x98, 0x98, 255})
	}
	mark := func(img *image.NRGBA) {
		fill(img, pixels.Rect{X: 150, Y: 40, W: 100, H: 5}, color.NRGBA{0x40, 0xF0, 0xFF, 255})
	}
	frames := [][]byte{
		[]byte("not a frame"),
		frame(401, ground(120)), // a ground before Plymouth, which no check holds against the image
		frame(402, menu),
		frame(403, menu),
		frame(404, mark),
		frame(405, mark),
		frame(406, ground(40)),
		frame(407, ground(40)),
		frame(408, ground(20)),
	}
	dir := t.TempDir()
	var asked []string
	all := make(chan struct{})
	reel := startFilm(func(p string) error {
		asked = append(asked, p)
		if len(asked) > len(frames) {
			return errors.New("the film is over")
		}
		if len(asked) == len(frames) {
			defer close(all)
		}
		return os.WriteFile(p, frames[len(asked)-1], 0o644)
	}, dir)
	<-all
	got := reel.stop()
	if len(got) != len(frames)-1 || reel.failed != 1 {
		t.Errorf("read %d frames, %d unreadable; want %d and 1", len(got), reel.failed, len(frames)-1)
	}
	for i, p := range asked[:len(frames)] {
		if want := filepath.Join(dir, fmt.Sprintf("%05d.ppm", i)); p != want {
			t.Errorf("frame %d asked for at %s, want %s", i, p, want)
		}
	}
	for name, w := range map[string]int{"menu": 402, "plymouth": 404, "worst-ground": 406, "last": 408} {
		img, err := pixels.ReadPNG(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := img.Bounds().Dx(); got != w {
			t.Errorf("%s.png is frame %d's, want %d's", name, got, w)
		}
	}
	pngs, _ := filepath.Glob(filepath.Join(dir, "*.png"))
	if !slices.Equal(pngs, []string{filepath.Join(dir, "last.png"), filepath.Join(dir, "menu.png"), filepath.Join(dir, "plymouth.png"), filepath.Join(dir, "worst-ground.png")}) {
		t.Errorf("kept %v", pngs)
	}
}

// The film: systemd-boot's menu by its grey bar, Plymouth by the mark's cyan on black (not the
// firmware's blue logo, not the wordmark's white), and the share a wrong ground covers.
func TestFilmStats(t *testing.T) {
	menu := solid(400, 200, tBlack)
	fill(menu, pixels.Rect{X: 100, Y: 90, W: 200, H: 16}, color.NRGBA{0x98, 0x98, 0x98, 255})
	if f := filmStats(filmRGBA(menu)); !f.menu || f.plymouth() {
		t.Errorf("menu: %+v", f)
	}
	logo := solid(400, 200, tBlack)
	fill(logo, pixels.Rect{X: 100, Y: 90, W: 40, H: 40}, color.NRGBA{0x30, 0x60, 0xC0, 255})
	fill(logo, pixels.Rect{X: 150, Y: 90, W: 60, H: 10}, color.NRGBA{0xF0, 0xF8, 0xFF, 255})
	if f := filmStats(filmRGBA(logo)); f.cyan != 0 || f.menu {
		t.Errorf("the firmware's logo: %+v", f)
	}
	ply := solid(400, 200, tBlack)
	fill(ply, pixels.Rect{X: 150, Y: 40, W: 100, H: 2}, color.NRGBA{0x40, 0xF0, 0xFF, 255})
	fill(ply, pixels.Rect{X: 150, Y: 140, W: 100, H: 2}, color.NRGBA{0x40, 0xF0, 0xFF, 255})
	fill(ply, pixels.Rect{X: 150, Y: 40, W: 2, H: 100}, color.NRGBA{0x40, 0xF0, 0xFF, 255})
	f := filmStats(filmRGBA(ply))
	if !f.plymouth() || f.mark != (pixels.Rect{X: 150, Y: 40, W: 100, H: 102}) {
		t.Errorf("Plymouth: %+v", f)
	}
	// A part of a frame is measured in the frame's own coordinates.
	if f := filmStats(filmRGBA(ply).SubImage(image.Rect(100, 20, 400, 200)).(*image.RGBA)); f.mark != (pixels.Rect{X: 150, Y: 40, W: 100, H: 102}) {
		t.Errorf("a part of Plymouth's frame: %+v", f)
	}
	ground := solid(400, 200, tBlack)
	fill(ground, pixels.Rect{X: 0, Y: 0, W: 400, H: 120}, color.NRGBA{0x28, 0x28, 0x28, 255})
	if f := filmStats(filmRGBA(ground)); math.Abs(f.cover-0.6) > 1e-9 || f.coverHex != "#282828" {
		t.Errorf("SystemBackground: %+v", f)
	}
	// A ground lfSurfaceTol off on each channel, the brightest's above and the darkest's below,
	// still covers; one more off does not.
	for _, c := range []struct {
		c   color.NRGBA
		hex string
	}{
		{color.NRGBA{0x2A, 0x26, 0x2A, 255}, "#282828"}, {color.NRGBA{0x0F, 0x1A, 0x1C, 255}, "#11181E"},
		{color.NRGBA{0x2B, 0x28, 0x28, 255}, ""}, {color.NRGBA{0x11, 0x18, 0x1B, 255}, ""},
	} {
		off := solid(400, 200, tBlack)
		fill(off, pixels.Rect{X: 0, Y: 0, W: 400, H: 120}, c.c)
		f := filmStats(filmRGBA(off))
		if want := map[bool]float64{true: 0.6, false: 0}[c.hex != ""]; math.Abs(f.cover-want) > 1e-9 || f.coverHex != c.hex {
			t.Errorf("%s: %+v", pixels.Hex(c.c), f)
		}
	}
}

// The film keeps its interval at the X9's size: it reads every frame it asks for, and reading a
// 2880x1800 frame costs well under filmInterval, so the boot's frames, which time the menu and
// Plymouth's start, are filmInterval apart. The cost is counted in looks at every pixel, the
// thread's CPU time for reading a frame over its time for one look on the same core, which a slower
// or busier host stretches alike; against the ticker's wall clock it would stretch only the
// reading. Twelve looks is 60 ms where a look takes 5 ms, as on a Core Ultra's P-core.
func TestFilmKeepsItsInterval(t *testing.T) {
	const header = "P6\n2880 1800\n255\n"
	ppm := append([]byte(header), make([]byte, 2880*1800*3)...)
	for i := len(header); i < len(ppm); i++ {
		ppm[i] = byte(i * 7)
	}
	var asked atomic.Int32
	third := make(chan struct{})
	reel := startFilm(func(p string) error {
		if asked.Add(1) == 3 {
			close(third)
		}
		return os.WriteFile(p, ppm, 0o644)
	}, t.TempDir())
	<-third
	if frames := reel.stop(); len(frames) != int(asked.Load()) || reel.failed > 0 {
		t.Fatalf("asked for %d frames, read %d, %d unreadable", asked.Load(), len(frames), reel.failed)
	}

	p := filepath.Join(t.TempDir(), "frame.ppm")
	if err := os.WriteFile(p, ppm, 0o644); err != nil {
		t.Fatal(err)
	}
	// The thread's CPU clock is this goroutine's only while the goroutine keeps the thread, and the
	// thread keeps one core: a hybrid CPU's cores are not faster at a look and at a reading alike,
	// and a thread moved between the two would count one core's reading in another's looks. The
	// goroutine never gives the thread back, so the thread, and its one core, end with the test.
	runtime.LockOSThread()
	var cpus, one unix.CPUSet
	if err := unix.SchedGetaffinity(0, &cpus); err != nil {
		t.Fatal(err)
	}
	for c := 0; one.Count() == 0; c++ {
		if cpus.IsSet(c) {
			one.Set(c)
		}
	}
	if err := unix.SchedSetaffinity(0, &one); err != nil {
		t.Fatal(err)
	}
	cpu := func() time.Duration {
		var ts unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
			t.Fatal(err)
		}
		return time.Duration(ts.Nano())
	}
	var looks []float64
	var read time.Duration
	for range 7 {
		img, err := qemu.DecodePPM(p)
		if err != nil {
			t.Fatal(err)
		}
		c0 := cpu()
		dark := 0
		for i := 0; i < len(img.Pix); i += 4 {
			if max(img.Pix[i], img.Pix[i+1], img.Pix[i+2]) <= 2 {
				dark++
			}
		}
		c1 := cpu()
		if img, err = qemu.DecodePPM(p); err != nil {
			t.Fatal(err)
		}
		if f := filmStats(img); f.black != float64(dark)/float64(2880*1800) {
			t.Fatalf("filmStats read %v black, a look %d pixels", f.black, dark)
		}
		read = cpu() - c1
		looks = append(looks, float64(read)/float64(c1-c0))
	}
	slices.Sort(looks)
	median := looks[len(looks)/2]
	t.Logf("reading a frame costs %.1f looks at it at the median (%.1f), %v of CPU on this host", median, looks, read.Round(time.Millisecond))
	if median > 12 {
		t.Errorf("reading a frame costs %.1f looks at it, want <= 12", median)
	}
}

// The film's report: a wrong ground after Plymouth fails it, one before does not; the menu's time
// on screen is reported; the mark is where Plymouth drew it whole, on the last screen it drew on.
func TestFilmReport(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	whole := pixels.Rect{X: 100, Y: 100, W: 200, H: 200}
	frames := []filmFrame{
		{at: ms(0), black: 1},
		{at: ms(100), black: 0.99, menu: true},
		{at: ms(1500), black: 0.99, menu: true},
		{at: ms(1600), cover: 0.9, coverHex: "#282828"},
		{at: ms(2000), black: 0.95, cyan: 500, w: 400, h: 400, mark: pixels.Rect{X: 100, Y: 200, W: 200, H: 100}},
		{at: ms(2100), black: 0.95, cyan: 900, w: 400, h: 400, mark: whole},
		{at: ms(2200), black: 0.95, cyan: 900, w: 400, h: 400, mark: whole},
		{at: ms(3000), cover: 0.3, coverHex: "#11181E"},
	}
	r := &report{dir: t.TempDir()}
	mark := r.filmReport(frames, 0)
	if mark == nil || mark[0] != 0.5 || mark[1] != 0.5 {
		t.Errorf("mark %v", mark)
	}
	got := map[string]result{}
	for _, x := range r.results {
		got[x.name] = x
	}
	if g := got["boot film: ground"]; !g.ok || !strings.Contains(g.detail, "#11181E 30%") {
		t.Errorf("ground: %+v", g)
	}
	if g := got["boot film: ground"]; !strings.Contains(g.detail, "menu on screen 1.5s") {
		t.Errorf("menu: %+v", g)
	}
	frames = append(frames, filmFrame{at: ms(3100), cover: 0.5, coverHex: "#282828"})
	r = &report{dir: t.TempDir()}
	r.filmReport(frames, 0)
	if r.results[0].ok {
		t.Errorf("half the screen #282828 after Plymouth passed: %+v", r.results[0])
	}
	r = &report{dir: t.TempDir()}
	if r.filmReport(frames[:4], 2) != nil || r.results[0].ok {
		t.Errorf("no Plymouth: %+v", r.results)
	}
	// Plymouth draws on the firmware's framebuffer first: the mark is read only from the frames of
	// the last screen it drew on, as shares of it, however large the firmware's screen drew it.
	frames = []filmFrame{
		{at: ms(1000), black: 0.95, cyan: 900, w: 1280, h: 800, mark: pixels.Rect{X: 415, Y: 115, W: 450, H: 450}},
		{at: ms(1100), black: 0.95, cyan: 900, w: 1280, h: 800, mark: pixels.Rect{X: 415, Y: 115, W: 450, H: 450}},
		{at: ms(2000), black: 0.95, cyan: 3600, w: 2880, h: 1800, mark: pixels.Rect{X: 1240, Y: 600, W: 400, H: 400}},
	}
	r = &report{dir: t.TempDir()}
	if mark := r.filmReport(frames, 0); mark == nil || mark[0] != 0.5 || mark[1] != 800.0/1800 {
		t.Errorf("a mark across screens: %v", mark)
	}
}
