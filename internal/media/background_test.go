package media

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"testing"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
)

func TestBackgroundJPEG(t *testing.T) {
	photo := picture.SlateAt("Driveway", 640, 480)
	t.Setenv("PATH", "")
	got, err := BackgroundJPEG(t.Context(), rc.Frame{JPEG: photo}, Acceleration{})
	if err != nil || len(got) != len(photo) || &got[0] != &photo[0] {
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

func TestBackgroundLargeJPEG(t *testing.T) {
	requireWorker(t)
	for _, size := range []struct{ w, h, wantW, wantH int }{
		{1920, 1080, 640, 360},
		{900, 1600, 360, 640},
	} {
		photo := picture.SlateAt("Yard", size.w, size.h)
		data, err := BackgroundJPEG(t.Context(), rc.Frame{JPEG: photo}, Acceleration{})
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds().Dx() != size.wantW || img.Bounds().Dy() != size.wantH {
			t.Fatalf("wrong thumbnail for %d×%d: %v", size.w, size.h, err)
		}
		// If a session stops before the live worker supplies a thumbnail,
		// both cards must still use the camera's last JPEG.
		k := profile{Config: small, backend: "software"}
		cards, err := buildViewCards(t.Context(), k, photo, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(cards.sleeping[0].loop) != small.FPS || len(cards.waking[0].loop) != small.FPS {
			t.Fatal("incomplete status cards after a short session")
		}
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
