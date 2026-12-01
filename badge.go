package main

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// Pixmap is a(iiay): non-premultiplied ARGB32 in network byte order.
type Pixmap struct {
	Width  int32
	Height int32
	Data   []byte
}

var badgeSizes = []int{64, 32}

var badgeFont = sync.OnceValue(func() *sfnt.Font {
	f, err := sfnt.Parse(gobold.TTF)
	if err != nil {
		panic("parse embedded font: " + err.Error())
	}
	return f
})

func renderBadgePixmaps(count int, thresholds []Threshold) []Pixmap {
	t := thresholdFor(thresholds, count)
	out := make([]Pixmap, 0, len(badgeSizes))
	for _, size := range badgeSizes {
		out = append(out, toPixmap(renderBadge(count, size, t)))
	}
	return out
}

func renderMissingPixmaps() []Pixmap { return renderGlyphPixmaps("?") }

func renderErrorPixmaps() []Pixmap { return renderGlyphPixmaps("!") }

func renderGlyphPixmaps(label string) []Pixmap {
	t := Threshold{Min: 0, Bg: gray, Fg: contrastColor(gray)}
	out := make([]Pixmap, 0, len(badgeSizes))
	for _, size := range badgeSizes {
		out = append(out, toPixmap(renderLabel(label, size, t)))
	}
	return out
}

func renderBadge(count, size int, t Threshold) *image.RGBA {
	label := strconv.Itoa(count)
	if count > 999 {
		label = "999+"
	}
	return renderLabel(label, size, t)
}

func renderLabel(label string, size int, t Threshold) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	scale := float64(size) / 64
	inset := math.Max(1, 1*scale)
	radius := 13 * scale
	fillRoundedRect(img, image.Rect(
		int(inset), int(inset), size-int(inset), size-int(inset),
	), radius, t.Bg)

	fontSize := 40.0
	switch len([]rune(label)) {
	case 3:
		fontSize = 32
	case 4:
		fontSize = 26
	}
	face, err := opentype.NewFace(badgeFont(), &opentype.FaceOptions{
		Size:    fontSize * scale,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		panic("create font face: " + err.Error())
	}
	defer face.Close()

	d := &font.Drawer{Dst: img, Src: image.NewUniform(t.Fg), Face: face}
	bounds, _ := d.BoundString(label)
	// Center the ink, not the advance.
	x := float64(size)/2 - float64(bounds.Min.X+bounds.Max.X)/128
	y := float64(size)/2 - float64(bounds.Min.Y+bounds.Max.Y)/128
	d.Dot = fixed.P(int(math.Round(x)), int(math.Round(y)))
	d.DrawString(label)
	return img
}

func fillRoundedRect(dst *image.RGBA, r image.Rectangle, radius float64, c color.RGBA) {
	x0, y0 := float64(r.Min.X), float64(r.Min.Y)
	x1, y1 := float64(r.Max.X), float64(r.Max.Y)
	cx0, cy0 := x0+radius, y0+radius
	cx1, cy1 := x1-radius, y1-radius

	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			cx := math.Min(math.Max(px, cx0), cx1)
			cy := math.Min(math.Max(py, cy0), cy1)
			dist := math.Hypot(px-cx, py-cy) - radius
			coverage := math.Min(math.Max(0.5-dist, 0), 1)
			if coverage == 0 {
				continue
			}
			a := float64(c.A) / 255 * coverage
			// image.RGBA is premultiplied.
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(math.Round(float64(c.R) * a)),
				G: uint8(math.Round(float64(c.G) * a)),
				B: uint8(math.Round(float64(c.B) * a)),
				A: uint8(math.Round(255 * a)),
			})
		}
	}
}

func toPixmap(img *image.RGBA) Pixmap {
	b := img.Bounds()
	data := make([]byte, 0, b.Dx()*b.Dy()*4)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.RGBAAt(x, y) // premultiplied
			a, r, g, bl := c.A, c.R, c.G, c.B
			switch {
			case a == 0:
				r, g, bl = 0, 0, 0
			case a != 255:
				r = uint8(uint32(r) * 255 / uint32(a))
				g = uint8(uint32(g) * 255 / uint32(a))
				bl = uint8(uint32(bl) * 255 / uint32(a))
			}
			data = append(data, a, r, g, bl)
		}
	}
	return Pixmap{Width: int32(b.Dx()), Height: int32(b.Dy()), Data: data}
}
