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

type canvas struct{ *image.RGBA }

func blank() canvas { return canvas{image.NewRGBA(image.Rect(0, 0, width, height))} }

func (c canvas) box(x, y, w, h int, ink uint32) {
	col := color.RGBA{uint8(ink >> 16), uint8(ink >> 8), uint8(ink), 255}
	draw.Draw(c, image.Rect(x, y, x+w, y+h), image.NewUniform(col), image.Point{}, draw.Src)
}

func (c canvas) disc(x, y, r int, ink uint32) {
	for dy := -r; dy <= r; dy++ {
		dx := int(math.Sqrt(float64(r*r - dy*dy)))
		c.box(x-dx, y+dy, dx*2+1, 1, ink)
	}
}

func (c canvas) jpeg() []byte {
	var b bytes.Buffer
	// The dimensions are fixed, and bytes.Buffer writes never fail.
	if err := jpeg.Encode(&b, c.RGBA, &jpeg.Options{Quality: 88}); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// Slate renders a status card for a sleeping, waking, or unavailable camera.
func Slate(label string) []byte {
	const bg = 0x101c2c
	c := blank()
	c.box(0, 0, width, height, bg)
	for _, x := range []int{22, width - 24} {
		for _, y := range []int{22, height - 24} {
			c.box(x, min(y, height-42), 2, 20, 0x364c65)
			c.box(min(x, width-42), y, 20, 2, 0x364c65)
		}
	}
	switch label {
	case "Waking camera":
		c.disc(240, 106, 24, 0xffce7a)
		c.box(210, 113, 60, 20, bg)
		c.box(207, 118, 66, 3, 0xffce7a)
		c.box(220, 126, 40, 3, 0xffce7a)
	case "Unavailable":
		c.disc(240, 104, 26, 0xff8668)
		c.disc(240, 104, 22, bg)
		c.box(237, 89, 6, 17, 0xff8668)
		c.disc(240, 115, 3, 0xff8668)
	default:
		c.disc(237, 103, 28, 0xa1d4ff)
		c.disc(249, 93, 24, bg)
		c.box(252, 81, 3, 17, 0xa1d4ff)
		c.box(245, 88, 17, 3, 0xa1d4ff)
		c.box(266, 101, 4, 4, 0xa1d4ff)
	}
	c.text(label, 151, 3)
	return c.jpeg()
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
