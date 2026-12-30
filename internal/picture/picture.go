// Package picture renders deterministic JPEG frames for the camera simulator.
// Returned slices belong to the caller. Static slates can be reused across ticks.
package picture

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"sync"
)

const width, height = 480, 270
const statusBlue = 0x101c2c

type canvas struct{ *image.RGBA }

func blank() canvas { return canvas{image.NewRGBA(image.Rect(0, 0, width, height))} }

func (c canvas) box(x, y, w, h int, ink uint32) {
	col := color.RGBA{uint8(ink >> 16), uint8(ink >> 8), uint8(ink), 255}
	// Pass the concrete destination so draw.Draw can use its RGBA fill path.
	draw.Draw(c.RGBA, image.Rect(x, y, x+w, y+h), image.NewUniform(col), image.Point{}, draw.Src)
}

func (c canvas) disc(x, y, r int, ink uint32) {
	for dy := -r; dy <= r; dy++ {
		dx := int(math.Sqrt(float64(r*r - dy*dy)))
		c.box(x-dx, y+dy, dx*2+1, 1, ink)
	}
}

func (c canvas) jpeg() []byte {
	var b bytes.Buffer
	// The canvas has validated dimensions and bytes.Buffer writes never fail.
	if err := jpeg.Encode(&b, c.RGBA, &jpeg.Options{Quality: 88}); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// Slate is the fixed-size JPEG used by the core and its preview consumers.
func Slate(label string) []byte {
	return SlateAt(label, width, height)
}

// SlateAt encodes an explicitly requested status snapshot.
func SlateAt(label string, w, h int) []byte {
	return NamedSlateAt(label, "", w, h)
}

// NamedSlateAt makes a snapshot when the video cache is not running.
func NamedSlateAt(label, name string, w, h int) []byte {
	art := RenderSlate(label, w, h)
	DrawCameraName(art, name)
	return canvas{art}.jpeg()
}

// RenderSlate draws directly into the output pixel grid. Use the shorter fit
// for the icon and lettering so an unusual aspect ratio never stretches them.
func RenderSlate(label string, w, h int) *image.RGBA {
	art := image.NewRGBA(image.Rect(0, 0, w, h))
	DrawSlate(art, label)
	return art
}

// DrawSlate replaces the entire zero-origin canvas, including any heartbeat
// drawn on the previous card in the batch.
func DrawSlate(art *image.RGBA, label string) {
	statusBase(art, nil).status(label, "")
}

// RenderSleeping paints the sleeping graphic over a softened last view.
// A missing or empty view gives the ordinary camera sleeping card.
func RenderSleeping(background image.Image, w, h int) *image.RGBA {
	return RenderSleepingSince(background, w, h, "")
}

// RenderSleepingSince adds the caller's formatted time below the sleeping
// label. Leave subtitle empty to retain the uncaptioned card.
func RenderSleepingSince(background image.Image, w, h int, subtitle string) *image.RGBA {
	return statusBase(image.NewRGBA(image.Rect(0, 0, w, h)), NewBackdrop(background, w, h)).status("Camera sleeping", subtitle)
}

// RenderStatusPair fits and blurs the last view once. Each overlay has its
// own pixels so the two cards can be encoded independently.
func RenderStatusPair(background image.Image, w, h int, subtitle string) (sleeping, waking *image.RGBA) {
	return NewBackdrop(background, w, h).RenderStatusPair(w, h, subtitle)
}

// RenderStatusPair draws both overlays at the requested resolution. A nil
// backdrop selects the same blue background as on first startup.
func (background *Backdrop) RenderStatusPair(w, h int, subtitle string) (sleeping, waking *image.RGBA) {
	base := statusBase(image.NewRGBA(image.Rect(0, 0, w, h)), background)
	wake := canvas{image.NewRGBA(base.Rect)}
	copy(wake.Pix, base.Pix)
	return base.status("Camera sleeping", subtitle), wake.status("Waking camera", "")
}

// DrawCameraName puts the display name inside the upper-left corner. Keep
// the same placement and reserve room for both heartbeat phases on the right.
func DrawCameraName(art *image.RGBA, name string) {
	if name == "" {
		return
	}
	w, h := art.Rect.Dx(), art.Rect.Dy()
	scale := min(float64(w)/width, float64(h)/height)
	inset := int(math.Round(35 * scale))
	cell := max(1, 1.25*scale)
	outline := max(1, int(cell/3))
	available := w - 2*inset - max(8, int(math.Round(26*scale)))
	limit := available / int(math.Round(6*cell))
	if inset+int(math.Round(7*cell))+outline > h/4 || limit < 1 {
		return // icon-only thumbnail
	}
	if len(name) > limit {
		if limit < 5 {
			return
		}
		// Keep a distinguishing suffix such as a door or camera number.
		tail := (limit - 3) / 2
		name = name[:limit-3-tail] + "..." + name[len(name)-tail:]
	}
	c := canvas{art}
	c.textLayer(name, inset, inset, cell, outline, statusBlue)
	c.textLayer(name, inset, inset, cell, 0, 0xa4b8cd)
}

// DrawHeartbeat paints one of the two cached status frames just inside the
// upper-right viewfinder corner. The opaque backing keeps both positions
// readable on a bright scene and lets the encoder reuse the same canvas.
func DrawHeartbeat(art *image.RGBA, right bool) {
	c := canvas{art}
	scale := min(float64(c.Rect.Dx())/width, float64(c.Rect.Dy())/height)
	px := func(n int) int { return int(math.Round(float64(n) * scale)) }
	side, gap := max(2, px(7)), max(1, px(2))
	inset := max(1, px(30))
	x, y := c.Rect.Max.X-inset-2*side-gap, c.Rect.Min.Y+inset
	leftInk, rightInk := uint32(0xb4e6ff), uint32(0x45617c)
	if right {
		leftInk, rightInk = rightInk, leftInk
	}
	c.box(x-gap, y-gap, 2*side+3*gap, side+2*gap, statusBlue)
	c.box(x, y, side, side, leftInk)
	c.box(x+side+gap, y, side, side, rightInk)
}

func statusBase(art *image.RGBA, background *Backdrop) canvas {
	c := canvas{art}
	c.box(0, 0, art.Rect.Dx(), art.Rect.Dy(), statusBlue)
	if background != nil {
		c.backdrop(background)
	}
	return c
}

func (c canvas) status(label, subtitle string) *image.RGBA {
	w, h := c.Rect.Dx(), c.Rect.Dy()
	scale := min(float64(w)/width, float64(h)/height)
	px := func(n int) int { return int(math.Round(float64(n) * scale)) }
	cx, cy := w/2, h/2
	// Pixel-font cells land on whole pixels. On thumbnails too small for
	// even a one-pixel font, center just the symbol.
	cell := max(1, px(3))
	textWidth := (6*len(label) - 1) * cell
	if textWidth+2*max(2, px(22)) <= w && h >= 32 {
		y := cy + px(16)
		c.textAt(label, (w-textWidth)/2, y, cell)
		if subtitle != "" {
			c.subtitle(subtitle, y+7*cell+max(3, px(12)), max(1, cell/2), max(4, px(14)))
		}
	} else {
		scale = float64(min(w, h)) / 100
		cy += px(31)
	}
	if min(w, h) >= 48 {
		inset, length, stroke := px(22), max(2, px(20)), max(1, px(2))
		for _, x := range []int{inset, w - inset - stroke} {
			for _, y := range []int{inset, h - inset - stroke} {
				c.box(x, min(y, h-inset-length), stroke, length, 0x364c65)
				c.box(min(x, w-inset-length), y, length, stroke, 0x364c65)
			}
		}
	}
	disc := func(x, y, radius int, ink uint32) {
		c.disc(cx+px(x), cy+px(y), max(1, px(radius)), ink)
	}
	box := func(x, y, dx, dy int, ink uint32) {
		c.box(cx+px(x), cy+px(y), max(1, px(dx)), max(1, px(dy)), ink)
	}
	switch label {
	case "Waking camera":
		// Clip the sun to the horizon, keeping the scene between the rays.
		sky := canvas{c.SubImage(image.Rect(0, 0, w, cy+px(-22))).(*image.RGBA)}
		sky.disc(cx, cy+px(-29), max(1, px(24)), 0xffce7a)
		box(-33, -17, 66, 3, 0xffce7a)
		box(-20, -9, 40, 3, 0xffce7a)
	case "Unavailable":
		disc(0, -31, 26, 0xff8668)
		disc(0, -31, 22, statusBlue)
		box(-3, -46, 6, 17, 0xff8668)
		disc(0, -20, 3, 0xff8668)
	default:
		// Leave the crescent's cutout untouched so the scene shows through.
		x, y, r := cx+px(-3), cy+px(-32), max(1, px(28))
		cutX, cutY, cutR := cx+px(9), cy+px(-42), max(1, px(24))
		for j := y - r; j <= y+r; j++ {
			for i := x - r; i <= x+r; i++ {
				if (i-x)*(i-x)+(j-y)*(j-y) <= r*r && (i-cutX)*(i-cutX)+(j-cutY)*(j-cutY) > cutR*cutR {
					c.SetRGBA(i, j, color.RGBA{0xa1, 0xd4, 0xff, 0xff})
				}
			}
		}
		box(12, -54, 3, 17, 0xa1d4ff)
		box(5, -47, 17, 3, 0xa1d4ff)
		box(26, -34, 4, 4, 0xa1d4ff)
	}
	return c.RGBA
}

// Paint the stationary landscape only once. Each live frame gets its own copy.
var harbor = sync.OnceValue(func() canvas {
	c := blank()
	c.box(0, 0, width, 42, 0x101c2c)
	c.box(0, 42, width, 111, 0xffab78)
	c.disc(334, 112, 39, 0xffe69f)
	c.box(0, 153, width, 75, 0x3f929d)
	for x := range width {
		// Two mountain ridges on the distant shore.
		d := float64(x)
		h := 32 + int(14*math.Sin(d/36)+11*math.Sin(d/14))
		c.box(x, 153-h, 1, h, 0xa46976)
		h = 19 + int(9*math.Cos(d/39)+8*math.Sin(d/23))
		c.box(x, 153-h, 1, h, 0x474264)
	}
	for i := range 9 {
		c.box(291+i*6, 154+i*8, 87-i*8, 3, 0xf6c98c)
	}
	c.box(0, 228, width, 42, 0x101c2c)
	c.disc(23, 21, 6, 0xff594d)
	c.textAt("LIVE", 40, 14, 2)
	return c
})

// Live renders a simulated camera frame. The sailboat crosses the harbor
// independently of wall time, so a replay of the same sequence is reproducible.
func Live(camera string, seq uint64) []byte {
	c := blank()
	copy(c.Pix, harbor().Pix)
	x := (width/2 + int(seq%120)*4) % width
	for i := range 42 {
		c.box(x-i/2, 150+i, i/2+1, 1, 0xfffcdf)
		c.box(x+4, 161+i*3/4, i/2+1, 1, 0xffd072)
	}
	for i := range 10 {
		c.box(x-30+i, 195+i, 64-2*i, 1, 0x17293c)
	}
	tag := fmt.Sprintf("#%06d", seq)
	c.textAt(tag, width-16-12*len(tag), 14, 2)
	c.text(camera, 242, 2)
	return c.jpeg()
}
