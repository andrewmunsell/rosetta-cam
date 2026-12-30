package picture

import (
	"bytes"
	"image"
	"image/jpeg"
	"math"
	"strings"
	"testing"
)

func TestCameraName(t *testing.T) {
	for ch := byte(' '); ch <= '~'; ch++ {
		if _, ok := glyph[ch]; !ok && (ch < 'a' || ch > 'z') {
			t.Errorf("missing name glyph %q", ch)
		}
	}
	for _, size := range []image.Point{{160, 90}, {320, 180}, {640, 360}, {360, 640}, {1280, 720}} {
		w, h := size.X, size.Y
		art := RenderSleepingSince(nil, w, h, shortTime)
		DrawHeartbeat(art, true)
		plain := bytes.Clone(art.Pix)
		DrawCameraName(art, "")
		if !bytes.Equal(plain, art.Pix) {
			t.Fatal("empty name affected artwork")
		}
		long := strings.Repeat("A", 95)
		DrawCameraName(art, long+"1")
		if bytes.Equal(plain, art.Pix) {
			t.Fatalf("missing name on %v", size)
		}
		first := bytes.Clone(art.Pix)
		DrawHeartbeat(art, true)
		if !bytes.Equal(first, art.Pix) || !bytes.Equal(plain[art.Stride*(h/4):], art.Pix[art.Stride*(h/4):]) {
			t.Fatalf("name overlaps indicator or central artwork on %v", size)
		}
		copy(art.Pix, plain)
		DrawCameraName(art, long+"2")
		if bytes.Equal(first, art.Pix) {
			t.Fatalf("name lost distinguishing suffix on %v", size)
		}
	}
}

func TestCameraNameStyle(t *testing.T) {
	// At 640×360 the corner ends at pixel 31 on both axes. Measure the
	// lettering separately from its outline and the rest of the card.
	art := image.NewRGBA(image.Rect(0, 0, 640, 360))
	DrawCameraName(art, "Backyard")
	var ink image.Rectangle
	for y := range art.Rect.Dy() {
		for x := range art.Rect.Dx() {
			p := art.RGBAAt(x, y)
			if p.G > 100 {
				ink = ink.Union(image.Rect(x, y, x+1, y+1))
				if p.G > 205 {
					t.Fatal("camera name should be dimmer than the status title")
				}
			}
		}
	}
	if ink.Min != image.Pt(47, 47) || ink.Dy() != 12 {
		t.Fatalf("unexpected camera name bounds: %v", ink)
	}
}

func TestFrames(t *testing.T) {
	frames := [][]byte{
		Slate("Camera sleeping"), Slate("Waking camera"), Slate("Unavailable"),
		Live("yard", 14), Live("yard", 15), Live("porch", 15),
	}
	for i, data := range frames {
		im, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := im.Bounds(); b.Dx() != 480 || b.Dy() != 270 {
			t.Fatalf("frame %d dimensions: %v", i, b)
		}
		for j, prev := range frames[:i] {
			if bytes.Equal(data, prev) {
				t.Fatalf("frames %d and %d are identical", i, j)
			}
		}
	}
	if !bytes.Equal(frames[3], Live("yard", 14)) {
		t.Fatal("live replay must be deterministic")
	}
}

func TestHeartbeat(t *testing.T) {
	for _, size := range []image.Point{{16, 16}, {160, 90}, {640, 360}, {1280, 720}, {540, 960}, {768, 768}} {
		w, h := size.X, size.Y
		art := RenderSleepingSince(nil, w, h, "SINCE 20:10")
		DrawHeartbeat(art, false)
		left := bytes.Clone(art.Pix)
		DrawHeartbeat(art, true)
		var dimmed, lit image.Rectangle
		for y := range h {
			for x := range w {
				i := art.PixOffset(x, y)
				if left[i] == art.Pix[i] {
					continue
				}
				pixel := image.Rect(x, y, x+1, y+1)
				if left[i] > art.Pix[i] {
					dimmed = dimmed.Union(pixel)
				} else {
					lit = lit.Union(pixel)
				}
			}
		}
		if dimmed.Dx() < 2 || dimmed.Dx() != dimmed.Dy() || dimmed.Size() != lit.Size() ||
			dimmed.Min.Y != lit.Min.Y || dimmed.Max.X >= lit.Min.X ||
			dimmed.Min.X < w/2 || lit.Max.Y > h/4 {
			t.Fatalf("%v: unexpected blocks %v and %v", size, dimmed, lit)
		}
		DrawHeartbeat(art, false)
		if !bytes.Equal(left, art.Pix) {
			t.Fatalf("%v: second phase damaged the card", size)
		}
		DrawSlate(art, "Waking camera")
		if !bytes.Equal(art.Pix, RenderSlate("Waking camera", w, h).Pix) {
			t.Fatalf("%v: reused canvas retained previous artwork or heartbeat", size)
		}
	}
}

func TestLiveAnimation(t *testing.T) {
	a, err := jpeg.Decode(bytes.NewReader(Live("yard", 24)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := jpeg.Decode(bytes.NewReader(Live("yard", 48)))
	if err != nil {
		t.Fatal(err)
	}
	// Check the scene, excluding the frame counter and camera label.
	for y := 64; y < 220; y++ {
		for x := range 480 {
			if a.At(x, y) != b.At(x, y) {
				return
			}
		}
	}
	t.Fatal("scene does not move")
}

func TestNativeSlates(t *testing.T) {
	for _, size := range [][2]int{{16, 16}, {320, 180}, {640, 360}, {1280, 720}, {540, 960}, {768, 768}} {
		w, h := size[0], size[1]
		for _, label := range []string{"Camera sleeping", "Waking camera", "Unavailable"} {
			data := SlateAt(label, w, h)
			im, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if b := im.Bounds(); b.Dx() != w || b.Dy() != h {
				t.Fatalf("%s: got %v, want %dx%d", label, b, w, h)
			}
			// Even a thumbnail must show a recognizable colored mark.
			y := im.(*image.YCbCr)
			peak := byte(0)
			for _, v := range y.Y {
				peak = max(peak, v)
			}
			if peak < 90 {
				t.Fatalf("%dx%d %s missing icon", w, h, label)
			}
			if w < 320 {
				continue
			}
			// Corners should be drawn on the outer edges of the actual
			// canvas, even for square and portrait video.
			inset := int(math.Round(22 * min(float64(w)/480, float64(h)/270)))
			for _, x := range []int{inset, w - inset - 1} {
				if v := y.YCbCrAt(x, inset+2).Y; v < 50 {
					t.Fatalf("%dx%d %s missing corner at %d", w, h, label, x)
				}
			}
			// The 5x7 glyphs are centered on the native pixel grid.
			cell := int(math.Round(3 * min(float64(w)/480, float64(h)/270)))
			left := (w - (len(label)*6-1)*cell) / 2
			mid := h/2 + int(math.Round(16*min(float64(w)/480, float64(h)/270))) + 3*cell
			if y.YCbCrAt(left, mid).Y < 180 || y.YCbCrAt(left-1, mid).Y > 65 {
				t.Fatalf("%dx%d %s missing sharp leading edge", w, h, label)
			}
		}
	}
}
