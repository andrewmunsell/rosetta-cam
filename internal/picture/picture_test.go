package picture

import (
	"bytes"
	"image/jpeg"
	"testing"
)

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
