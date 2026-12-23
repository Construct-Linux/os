package pixels

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"testing"
)

func TestEdgeWidthAndRuns(t *testing.T) {
	p := []float64{0, 0.25, 0.5, 0.75, 1, 1}
	if w, ok := edgeWidth(p, 0, 1, 1); !ok || math.Abs(w-3.2) > 1e-9 {
		t.Errorf("ramp %v %v", w, ok)
	}
	if _, ok := edgeWidth([]float64{0, 0, 0}, 0, 1, 1); ok {
		t.Error("an edge in no ink")
	}
	if r := runs([]float64{0, 0.5, 1, 0, 0, 0.3}); len(r) != 2 || r[0] != [2]int{1, 2} || r[1] != [2]int{5, 5} {
		t.Errorf("runs %v", r)
	}
	if m, v := meanVar([]float64{1, 3}); m != 2 || v != 1 {
		t.Errorf("meanVar %v %v", m, v)
	}
	if median(nil) != 0 || median([]float64{3, 1, 2}) != 2 {
		t.Error("median")
	}
}

// Light text on dark and dark on light read alike: coverage is of the text's colour over its
// ground, whichever is lighter.
func TestCoverageOfLight(t *testing.T) {
	fg, bg := color.NRGBA{0x11, 0x18, 0x1E, 255}, color.NRGBA{0xF4, 0xF6, 0xF8, 255}
	img := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	draw.Draw(img, img.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
	img.SetNRGBA(3, 3, Tint(fg, bg, 0.5))
	img.SetNRGBA(4, 3, fg)
	c := CoverageOf(img, img.Bounds(), fg, bg)
	if math.Abs(c.at(3, 3)-0.5) > 0.01 || c.at(4, 3) != 1 || c.at(0, 0) != 0 {
		t.Errorf("%v %v %v", c.at(3, 3), c.at(4, 3), c.at(0, 0))
	}
}

func TestHConcat(t *testing.T) {
	a := InkMap{w: 2, h: 1, a: []float64{1, 0.5}}
	b := InkMap{w: 1, h: 2, a: []float64{0.25, 0.75}}
	c := HConcat([]InkMap{a, b}, 1)
	if c.w != 5 || c.h != 2 || c.at(0, 0) != 1 || c.at(1, 0) != 0.5 || c.at(3, 0) != 0.25 || c.at(3, 1) != 0.75 || c.at(0, 1) != 0 {
		t.Errorf("%+v", c)
	}
}
