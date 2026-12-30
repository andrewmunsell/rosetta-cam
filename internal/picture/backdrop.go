package picture

import (
	"image"
	"image/draw"
	"math"
)

// Backdrop retains only softened source pixels, so a change in output size
// can redraw the lettering without keeping the original camera frame.
type Backdrop struct{ pixels *image.RGBA }

// NewBackdrop blurs at the smaller source resolution. Both scratch buffers
// are source-sized, even for a 4K profile.
func NewBackdrop(src image.Image, w, h int) *Backdrop {
	if src == nil || src.Bounds().Empty() {
		return nil
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	scale := min(float64(w)/float64(sw), float64(h)/float64(sh))
	in := image.NewRGBA(image.Rect(0, 0, sw, sh))
	draw.Draw(in, in.Rect, src, b.Min, draw.Src)
	tmp := image.NewRGBA(in.Rect)
	// About a five-pixel box at 640×360. For a smaller output, average
	// at least a destination pixel's footprint to avoid aliasing.
	radius := max(1, min(sw, sh)/180, int(math.Ceil(0.5/scale)))
	blurLines(tmp.Pix, in.Pix, sw, sh, 4, in.Stride, radius)
	blurLines(in.Pix, tmp.Pix, sh, sw, in.Stride, 4, radius)
	return &Backdrop{pixels: in}
}

func (c canvas) backdrop(bg *Backdrop) {
	in := bg.pixels
	sw, sh := in.Rect.Dx(), in.Rect.Dy()
	w, h := c.Rect.Dx(), c.Rect.Dy()
	scale := min(float64(w)/float64(sw), float64(h)/float64(sh))
	dw := max(1, int(math.Round(float64(sw)*scale)))
	dh := max(1, int(math.Round(float64(sh)*scale)))
	left, top := (w-dw)/2, (h-dh)/2

	xs := make([]sample, dw)
	for x := range xs {
		xs[x] = sampleAt(x, sw, dw, 4)
	}
	for y := range dh {
		s := sampleAt(y, sh, dh, in.Stride)
		row := c.Pix[c.PixOffset(left, top+y):]
		for x, t := range xs {
			for k := range 3 {
				a := t.mix(in.Pix[s.lo+t.lo+k], in.Pix[s.lo+t.hi+k])
				b := t.mix(in.Pix[s.hi+t.lo+k], in.Pix[s.hi+t.hi+k])
				// Two 8-bit interpolation weights, then retain 65% brightness.
				v := a*(256-s.frac) + b*s.frac
				const divisor = 20 << 16
				row[4*x+k] = byte((v*13 + divisor/2) / divisor)
			}
			row[4*x+3] = 255
		}
	}
}

// Run the same sliding window along rows and then columns. Clip at the
// source edges so a constant color stays constant all the way to the border.
func blurLines(dst, src []byte, length, count, step, stride, radius int) {
	for i := range count {
		for k := range 3 {
			base := i*stride + k
			sum, first, last := 0, 0, 0
			for j := range length {
				for last < min(j+radius+1, length) {
					sum += int(src[base+last*step])
					last++
				}
				if first < j-radius {
					sum -= int(src[base+first*step])
					first++
				}
				dst[base+j*step] = byte((sum + (last-first)/2) / (last - first))
			}
		}
	}
}

// A destination pixel center between two input samples, in byte offsets.
type sample struct{ lo, hi, frac int }

func sampleAt(i, in, out, step int) sample {
	center := int(int64(2*i+1)*int64(in)*128/int64(out)) - 128
	pos := min(max(center, 0), (in-1)*256)
	return sample{(pos / 256) * step, min(pos/256+1, in-1) * step, pos % 256}
}

func (s sample) mix(a, b byte) int { return int(a)*(256-s.frac) + int(b)*s.frac }
