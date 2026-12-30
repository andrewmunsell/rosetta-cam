package picture

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
)

func TestSleepingBackdrop(t *testing.T) {
	plain := RenderSlate("Camera sleeping", width, height)
	for _, bg := range []image.Image{nil, image.NewRGBA(image.Rectangle{})} {
		if !bytes.Equal(plain.Pix, RenderSleeping(bg, width, height).Pix) {
			t.Fatal("missing view changed the original sleeping card")
		}
	}

	// Include a non-zero source origin. A constant field reveals any
	// leftover dark paint inside the crescent or edge filtering artifacts.
	src := image.NewRGBA(image.Rect(10, 20, 330, 200))
	draw.Draw(src, src.Rect, image.NewUniform(color.RGBA{200, 120, 80, 255}), image.Point{}, draw.Src)
	got := RenderSleeping(src, width, height)
	for y := range height {
		for x := range width {
			want := plain.RGBAAt(x, y)
			if want == (color.RGBA{0x10, 0x1c, 0x2c, 255}) {
				want = color.RGBA{130, 78, 52, 255}
			}
			if v := got.RGBAAt(x, y); v != want {
				t.Fatalf("pixel (%d,%d) got %v, want %v", x, y, v, want)
			}
		}
	}
	if p := src.RGBAAt(10, 20); p.R != 200 {
		t.Fatal("modified caller's image")
	}
}

func TestSleepingBackdropFitAndBlur(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 640, 360))
	draw.Draw(src, image.Rect(320, 0, 640, 360), image.White, image.Point{}, draw.Src)
	// 640x360 fits a square profile with equal bars above and below.
	img := RenderSleeping(src, 1280, 1280)
	if img.Bounds() != image.Rect(0, 0, 1280, 1280) {
		t.Fatal(img.Bounds())
	}
	for _, y := range []int{279, 1000} {
		if img.RGBAAt(1000, y).R != 16 {
			t.Fatalf("missing letterbox at row %d", y)
		}
	}
	for _, y := range []int{280, 999} {
		if img.RGBAAt(1000, y).R != 166 {
			t.Fatalf("missing fitted picture at row %d", y)
		}
	}
	prev := img.RGBAAt(635, 300).R
	for x := 636; x < 646; x++ {
		next := img.RGBAAt(x, 300).R
		if next <= prev || next-prev > 18 {
			t.Fatalf("rough blur edge at %d: %d to %d", x, prev, next)
		}
		prev = next
	}
}

func TestSleepingFromJPEG(t *testing.T) {
	src, err := jpeg.Decode(bytes.NewReader(Live("yard", 0)))
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []image.Point{{16, 16}, {320, 180}, {640, 360}, {1280, 720}, {270, 480}} {
		img := RenderSleeping(src, size.X, size.Y)
		if img.Rect.Size() != size {
			t.Fatal(img.Rect)
		}
		if bytes.Equal(img.Pix, RenderSlate("Camera sleeping", size.X, size.Y).Pix) {
			t.Fatal("empty background")
		}
	}
}
