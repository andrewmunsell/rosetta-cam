package media

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"testing"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
)

func TestBackgroundJPEG(t *testing.T) {
	photo := solidJPEG(t, 150)
	t.Setenv("PATH", "")
	got, err := BackgroundJPEG(t.Context(), rc.Frame{JPEG: photo}, Acceleration{})
	if err != nil || !bytes.Equal(got, photo) {
		t.Fatalf("JPEG passthrough: %v", err)
	}
	for _, f := range []rc.Frame{
		{}, {JPEG: photo[:len(photo)/2]}, {Video: &rc.VideoPacket{Codec: rc.CodecH264, Data: []byte{1}}},
	} {
		if _, err := BackgroundJPEG(t.Context(), f, Acceleration{}); !errors.Is(err, rc.ErrInvalid) {
			t.Fatalf("invalid frame accepted: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := BackgroundJPEG(ctx, rc.Frame{JPEG: photo}, Acceleration{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored cancellation: %v", err)
	}
}

func TestBackgroundJPEGKeyframe(t *testing.T) {
	requireWorker(t)
	for _, codec := range []rc.Codec{rc.CodecH264, rc.CodecH265} {
		clip, err := encoded.Generate(t.Context(), codec, 960, 540, 1, 190)
		if err != nil {
			t.Fatal(err)
		}
		frame := rc.Frame{Video: &clip[0], JPEG: solidJPEG(t, 20)}
		intel := Acceleration{Backend: "intel", Device: "/dev/dri/renderD9999"}
		if _, err := BackgroundJPEG(t.Context(), frame, intel); err == nil {
			t.Fatal("strict Intel fell back")
		}
		intel.Fallback = "software"
		for _, accel := range []Acceleration{{}, intel} {
			data, err := BackgroundJPEG(t.Context(), frame, accel)
			if err != nil {
				t.Fatalf("%s: %v", codec, err)
			}
			img, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil || img.Bounds().Dx() != 640 || img.Bounds().Dy() != 360 {
				t.Fatalf("%s: incorrect background geometry: %v", codec, err)
			}
			r, _, _, _ := img.At(320, 180).RGBA()
			if r>>8 < 180 || r>>8 > 200 {
				t.Fatalf("%s: missing test marker", codec)
			}
		}
	}
}
