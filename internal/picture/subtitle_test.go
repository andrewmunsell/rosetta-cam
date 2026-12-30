package picture

import (
	"bytes"
	"image"
	"image/draw"
	"math"
	"strings"
	"testing"
)

const (
	shortTime = "SINCE 2026-12-29 19:02:43"
	longTime  = "SINCE Tuesday, December 29, 2026 07:01:35 PM PST"
)

func TestSubtitleLines(t *testing.T) {
	for _, text := range []string{shortTime, longTime, "SINCE 29/12/'26 (19:02:43) +01:00", `[UTC] 12:45:18.231 | "Tue"`} {
		for _, ch := range strings.ToUpper(text) {
			if _, ok := glyph[byte(ch)]; !ok {
				t.Fatalf("missing glyph %q", ch)
			}
		}
		for _, limit := range []int{25, 50} {
			lines := subtitleLines(text, limit)
			if strings.Join(lines, " ") != text || len(lines) != (len(text)+limit-1)/limit {
				t.Fatalf("split %q into %q for %d characters", text, lines, limit)
			}
			for _, line := range lines {
				if len(line) > limit {
					t.Errorf("line %q too long", line)
				}
			}
		}
	}
	if lines := subtitleLines(strings.Repeat("X", 60), 25); len(lines) != 0 {
		t.Fatal("showed a partial timestamp")
	}
}

func TestSleepingSince(t *testing.T) {
	for _, size := range []image.Point{{1280, 720}, {640, 360}, {320, 180}, {160, 90}, {180, 320}} {
		w, h := size.X, size.Y
		bright := image.NewRGBA(image.Rect(0, 0, w/4, h/4))
		draw.Draw(bright, bright.Rect, image.White, image.Point{}, draw.Src)
		plain := RenderSleeping(bright, w, h)
		if !bytes.Equal(plain.Pix, RenderSleepingSince(bright, w, h, "").Pix) {
			t.Fatalf("empty subtitle changed %v", size)
		}
		scale := min(float64(w)/width, float64(h)/height)
		cell := max(1, int(math.Round(3*scale)))
		belowTitle := h/2 + int(math.Round(16*scale)) + cell*7
		for _, text := range []string{shortTime, longTime} {
			im := RenderSleepingSince(bright, w, h, text)
			var light, shade int
			minX, maxX := w, -1
			for y := range h {
				for x := range w {
					got := im.RGBAAt(x, y)
					if got == plain.RGBAAt(x, y) {
						continue
					}
					if y <= belowTitle || y >= h-1 {
						t.Fatalf("%v subtitle overlaps header or bottom at %d", size, y)
					}
					if got.R > 240 {
						light++
						minX, maxX = min(minX, x), max(maxX, x)
					} else if got.R < 32 {
						shade++
					}
				}
			}
			if light == 0 || shade == 0 || minX == 0 || maxX >= w-1 || w-1-maxX-minX > 1 || w-1-maxX-minX < 0 {
				t.Fatalf("%v missing, clipped or off-center text %q, range %d..%d", size, text, minX, maxX)
			}
		}
	}
}
