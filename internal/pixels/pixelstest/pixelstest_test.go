package pixelstest

import (
	"image"
	"image/color"
	"testing"

	"github.com/Construct-Linux/os/internal/pixels"
)

// The pictures are what the measures' tests take them for: a flat colour, a rectangle of another
// painted over it and nowhere else, an edge covered by the share of each pixel inside it, and a
// colour drawn over a pixel at that share.
func TestPictures(t *testing.T) {
	g, accent := color.NRGBA{0x17, 0x20, 0x28, 255}, color.NRGBA{0x00, 0xE5, 0xFF, 255}
	img := Solid(4, 3, g)
	if b := img.Bounds(); b.Dx() != 4 || b.Dy() != 3 || pixels.At(img, 3, 2) != g || pixels.At(img, 0, 0) != g {
		t.Fatalf("Solid: %v", img.Bounds())
	}
	Fill(img, pixels.Rect{X: 1, Y: 1, W: 2, H: 2}, accent)
	for _, p := range []struct {
		x, y int
		want color.NRGBA
	}{{1, 1, accent}, {2, 2, accent}, {0, 1, g}, {3, 2, g}, {1, 0, g}, {2, 0, g}} {
		if got := pixels.At(img, p.x, p.y); got != p.want {
			t.Errorf("Fill at %d,%d: %v, want %v", p.x, p.y, got, p.want)
		}
	}
	left := func(fx, _ float64) bool { return fx < 1.25 }
	if a, b, c := Coverage(0, 0, left), Coverage(1, 0, left), Coverage(2, 0, left); a != 1 || b != 0.25 || c != 0 {
		t.Errorf("Coverage across x 1.25: %v %v %v", a, b, c)
	}
	above := func(_, fy float64) bool { return fy < 1.25 }
	if a, b, c := Coverage(0, 0, above), Coverage(0, 1, above), Coverage(0, 2, above); a != 1 || b != 0.25 || c != 0 {
		t.Errorf("Coverage across y 1.25: %v %v %v", a, b, c)
	}
	BlendAt(img, 0, 0, accent, 0)
	BlendAt(img, 3, 0, accent, 0.5)
	if pixels.At(img, 0, 0) != g || pixels.At(img, 3, 0) != pixels.Tint(accent, g, 0.5) {
		t.Errorf("BlendAt: %v %v", pixels.At(img, 0, 0), pixels.At(img, 3, 0))
	}
	// Nothing covered is nothing drawn: a transparent pixel stays so.
	clear := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	if BlendAt(clear, 0, 0, accent, 0); clear.NRGBAAt(0, 0) != (color.NRGBA{}) {
		t.Errorf("BlendAt nothing over a transparent pixel: %v", clear.NRGBAAt(0, 0))
	}
}
