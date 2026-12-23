// Package pixelstest draws the screens the measures' tests measure: flat colours, rectangles and
// antialiased edges, as a renderer leaves them.
package pixelstest

import (
	"image"
	"image/color"

	"github.com/Construct-Linux/os/internal/pixels"
)

// Solid is a w by h image of c.
func Solid(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

// Fill paints r of img with c.
func Fill(img *image.NRGBA, r pixels.Rect, c color.NRGBA) {
	for y := range r.H {
		for x := range r.W {
			img.SetNRGBA(r.X+x, r.Y+y, c)
		}
	}
}

// Coverage is how much of pixel (x, y) a shape covers, by 4x4 supersampling: the antialiasing a
// renderer gives an edge.
func Coverage(x, y int, inside func(fx, fy float64) bool) float64 {
	n := 0
	for i := range 4 {
		for j := range 4 {
			if inside(float64(x)+(float64(i)+0.5)/4, float64(y)+(float64(j)+0.5)/4) {
				n++
			}
		}
	}
	return float64(n) / 16
}

// BlendAt draws c over pixel (x, y) at coverage a.
func BlendAt(img *image.NRGBA, x, y int, c color.NRGBA, a float64) {
	if a <= 0 {
		return
	}
	img.SetNRGBA(x, y, pixels.Tint(c, pixels.At(img, x, y), a))
}
