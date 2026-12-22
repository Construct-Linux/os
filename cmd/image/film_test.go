package main

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Construct-Linux/os/internal/pixels"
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
