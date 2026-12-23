package main

import (
	"image"
	"image/color"
	"image/draw"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/pixels"
)

// Plymouth's prompt: the entry, its ring the accent around g and its corner the boot's black, where
// the script puts it at Plymouth's scale 1 on 1280x800 and at scale 2 on 2880x1800, the 1440x900
// layout. A flat box without a ring is not it, nor is a ringed box with square corners, nor the
// entry below the rows the prompt is looked for in, which end at 680 of 800.
func TestPromptLook(t *testing.T) {
	for _, c := range []struct {
		w, h, k, middle int
		below           bool
	}{{1280, 800, 1, 612, false}, {2880, 1800, 2, 1356, false}, {1280, 800, 1, 698, true}} {
		w, h := entryW*c.k, entryH*c.k
		at := image.Pt(c.w/2-w/2, c.middle-h/2)
		prompt := solid(c.w, c.h, tBlack)
		entry := pill(w, h, float64(entryRing*c.k), tG, tAccent)
		draw.Draw(prompt, entry.Bounds().Add(at), entry, image.Point{}, draw.Over)
		if ok, detail := promptLook(prompt, tAccent, tG, tBlack); ok == c.below || c.below && !strings.Contains(detail, "no #00E5FF ring") {
			t.Errorf("%dx%d at %d: %v, %s", c.w, c.h, c.middle, ok, detail)
		}
		flat := solid(c.w, c.h, tBlack)
		fill(flat, pixels.Rect{X: at.X, Y: at.Y, W: w, H: h}, color.NRGBA{0x1B, 0x22, 0x2A, 255})
		if ok, detail := promptLook(flat, tAccent, tG, tBlack); ok || !strings.Contains(detail, "no #00E5FF ring") {
			t.Errorf("%dx%d: a box without a ring: %v, %s", c.w, c.h, ok, detail)
		}
		box := solid(c.w, c.h, tBlack)
		fill(box, pixels.Rect{X: at.X, Y: at.Y, W: w, H: h}, tAccent)
		fill(box, pixels.Rect{X: at.X + 2*c.k, Y: at.Y + 2*c.k, W: w - 4*c.k, H: h - 4*c.k}, tG)
		if ok, detail := promptLook(box, tAccent, tG, tBlack); ok {
			t.Errorf("%dx%d: a ringed box with square corners passed: %s", c.w, c.h, detail)
		}
	}
}

// The grid after the password is its own result: a screen that cannot be read, or none at all, is
// no grid, and one readable screen with the grid back is.
func TestGridPlymouth(t *testing.T) {
	dir := t.TempDir()
	prompt := solid(1280, 800, tBlack)
	fill(prompt, pixels.Rect{X: 500, Y: 140, W: 280, H: 3}, tAccent)
	back := solid(1280, 800, tBlack)
	fill(back, pixels.Rect{X: 500, Y: 140, W: 280, H: 3}, tAccent)
	fill(back, pixels.Rect{X: 500, Y: 240, W: 280, H: 3}, tAccent)
	same, grid, broken := filepath.Join(dir, "same.png"), filepath.Join(dir, "grid.png"), filepath.Join(dir, "broken.png")
	if pixels.WritePNG(same, prompt) != nil || pixels.WritePNG(grid, back) != nil || os.WriteFile(broken, []byte("\x89PNG partial"), 0o644) != nil {
		t.Fatal("writing the screens")
	}
	for _, c := range []struct {
		name   string
		afters []string
		want   bool
	}{
		{"none", nil, false},
		{"unreadable", []string{broken}, false},
		{"unreadable, then the outro still", []string{broken, same}, false},
		{"unreadable, then the grid", []string{broken, grid}, true},
	} {
		if ok, why := gridPlymouth(prompt, c.afters); ok != c.want {
			t.Errorf("%s: %v (%s), want %v", c.name, ok, why, c.want)
		}
	}
}
