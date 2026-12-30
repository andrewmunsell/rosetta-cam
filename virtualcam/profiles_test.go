package virtualcam

import (
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"image/color"
	"io"
	"net/url"
	"slices"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
	"rosettacam/testkit/sim"
)

// Compare the lettering in the upper left, ignoring the scene, indicator
// and small differences from JPEG compression.
func checkSnapshotName(t *testing.T, img image.Image, name string) {
	t.Helper()
	b := img.Bounds()
	want := image.NewRGBA(b)
	picture.DrawCameraName(want, name)
	var ink, mismatches int
	for y := range b.Dy() / 5 {
		for x := range 4 * b.Dx() / 5 {
			pixel := want.RGBAAt(x, y)
			// A bright scene can match the muted text. Compare the strokes
			// and outline only, or the entire blue corner for a hidden name.
			if name != "" && pixel.A == 0 {
				continue
			}
			letter := pixel.G > 110
			if letter {
				ink++
			}
			_, green, _, _ := img.At(x, y).RGBA()
			if (green>>8 > 110) != letter {
				mismatches++
			}
		}
	}
	if name != "" && ink == 0 || mismatches > ink/10 {
		t.Fatalf("%v snapshot name %q: %d mismatches for %d lettering pixels", b.Size(), name, mismatches, ink)
	}
}

func TestProfileSelection(t *testing.T) {
	cfg := exampleConfig()
	cfg.Streams = map[string]Stream{
		"preview": {SourceQuality: "low", Video: Video{Width: 320, Height: 180}},
		"detail":  {SourceQuality: "high"},
		"tile":    {SourceQuality: "low", Video: Video{Width: 160, Height: 90}},
	}
	cfg.MainStream = "preview"
	d, err := New("yard", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Qualities(), []string{"low", "high"}) || d.cfg.Video.Width != 320 ||
		d.profiles[0].token != "main" || d.profiles[1].suffix != "/detail" || d.profiles[2].token != "tile" {
		t.Fatalf("incorrect selection: %+v", d.profiles)
	}
	for _, invalid := range []string{"", "unknown"} {
		cfg.MainStream = invalid
		if _, err := New("yard", cfg); err == nil {
			t.Fatal("accepted missing main stream")
		}
	}
	cfg.MainStream = "detail"
	cfg.Video.Width = 320
	if _, err := New("yard", cfg); err == nil {
		t.Fatal("accepted competing video and streams")
	}
	cfg.Video = Video{}
	for _, m := range []map[string]Stream{
		nil, {}, {"detail": {}, "main": {}}, {"detail": {}, "../other": {}},
		{"detail": {SourceQuality: "no space"}}, {"detail": {}, "invalid": {Video: Video{Height: 765}}},
	} {
		cfg.Streams = m
		if _, err := New("yard", cfg); err == nil {
			t.Fatalf("accepted streams %+v", m)
		}
	}
}

// Decode three simultaneous RTSP outputs from two distinct source encodes.
// Select the smaller input as main, and scale it again for a tiled view.
// The marker in each image distinguishes a native selection from a resized
// copy of the same picture. Readers stay connected on both transitions.
func TestSimultaneousProfiles(t *testing.T) {
	secret := rand.Text()
	d := newLoopbackDevice(t, "yard", secret)
	cfg := d.cfg
	cfg.Name = "North Garden"
	cfg.AdvertisedHost = "localhost" // Discover and play the advertised DNS URLs on an IPv4 listener.
	cfg.Video = Video{}
	cfg.MainStream = "preview"
	cfg.Streams = map[string]Stream{
		"detail":  {SourceQuality: "high", Video: Video{Width: 640, Height: 360}},
		"preview": {SourceQuality: "low", Video: Video{Width: 320, Height: 180}},
		"tile":    {SourceQuality: "low", Video: Video{Width: 160, Height: 90, FPS: 5}},
	}
	var err error
	d.Device, err = New("yard", cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := sim.NewCamera("yard", sim.CameraConfig{
		QualityClips: map[string]func(context.Context) ([]rc.VideoPacket, error){
			"high": func(ctx context.Context) ([]rc.VideoPacket, error) {
				return encoded.Generate(ctx, rc.CodecH265, 640, 360, 10, 216)
			},
			"low": func(ctx context.Context) ([]rc.VideoPacket, error) {
				return encoded.Generate(ctx, rc.CodecH264, 320, 180, 10, 104)
			},
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	p, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: c}},
		Recorders: map[string]rc.Recorder{"device": {Adapter: d, Cameras: []string{"yard"}, Qualities: d.Qualities()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-d.Ready():
	case <-ctx.Done():
		t.Fatal("device not ready")
	}

	media := soapCall(t, ctx, d.DeviceURL(), secret, "<d:GetCapabilities/>").Media
	readers := make([]io.Reader, len(d.profiles))
	snapshots := make([]string, len(d.profiles))
	for i, profile := range d.profiles {
		q := fmt.Sprintf("<m:GetStreamUri><m:ProfileToken>%s</m:ProfileToken></m:GetStreamUri>", profile.token)
		uri := soapCall(t, ctx, media, secret, q).URI
		if uri != d.StreamURL()+profile.suffix {
			t.Fatalf("unexpected URI %q for %s", uri, profile.token)
		}
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("recorder", secret)
		readers[i] = startDecoder(t, ctx, u.String(), secret)
		q = fmt.Sprintf("<m:GetSnapshotUri><m:ProfileToken>%s</m:ProfileToken></m:GetSnapshotUri>", profile.token)
		snapshot := soapCall(t, ctx, media, secret, q).SnapshotURI
		u, err = url.Parse(snapshot)
		if err != nil || u.Scheme != "http" || u.Host != fmt.Sprintf("localhost:%d", cfg.ONVIFPort) || u.User != nil {
			t.Fatalf("invalid snapshot URL for %s", profile.token)
		}
		snapshots[i] = u.RequestURI()
	}
	// A raw private frame must never appear, even briefly while waiting for
	// the new background. Its marker differs from every public test scene.
	const privateMarker = 168
	checkPrivate := func(token string, value int) {
		t.Helper()
		if value >= privateMarker-10 && value <= privateMarker+10 {
			t.Fatalf("unblurred private frame on %s", token)
		}
	}
	// Sample inside the test patch, to the left of the status icon. A
	// generic sleeping card can appear briefly while the new loop is built.
	expect := func(low, high int, sleeping bool) {
		t.Helper()
		timer := time.AfterFunc(7*time.Second, cancel)
		defer timer.Stop()
		for i, reader := range readers {
			profile := d.profiles[i]
			pixels := make([]byte, profile.Width*profile.Height)
			target := low
			if profile.token == "detail" {
				target = high
			}
			x, y := profile.Width/3, profile.Height/2
			var value int
			for consecutive := 0; consecutive < 3; {
				if _, err := io.ReadFull(reader, pixels); err != nil {
					t.Fatalf("RTSP %s expected marker %d, last %d: %v", profile.token, target, value, err)
				}
				value = int(pixels[y*profile.Width+x])
				checkPrivate(profile.token, value)
				if value >= target-12 && value <= target+12 {
					consecutive++
				} else {
					consecutive = 0
				}
			}
			if !sleeping {
				continue
			}
			for deadline := time.Now().Add(2 * time.Second); ; {
				img := digestSnapshot(t, ctx, d, secret, snapshots[i])
				if b := img.Bounds(); b.Dx() != profile.Width || b.Dy() != profile.Height {
					t.Fatalf("JPEG %s expected %dx%d, got %v", profile.token, profile.Width, profile.Height, b)
				}
				v := int(color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y)
				checkPrivate(profile.token, v)
				if v >= target-12 && v <= target+12 {
					checkSnapshotName(t, img, cfg.Name)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("JPEG %s expected marker %d, got %d", profile.token, target, v)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	expect(27, 27, true) // Cold start has no previous scene to display.
	if c.Stats().Starts != 0 {
		t.Fatal("passive profile access woke camera")
	}
	if err := p.Wake("yard", 15*time.Second); err != nil {
		t.Fatal(err)
	}
	expect(104, 216, false)
	if err := p.Release("yard"); err != nil {
		t.Fatal(err)
	}
	expect(104*65/100, 216*65/100, true)
	// A private keyframe must update every profile using status artwork,
	// even when neither profile uses the adapter's default input for live.
	clip, err := encoded.Generate(ctx, rc.CodecH265, 640, 360, 10, privateMarker)
	if err != nil {
		t.Fatal(err)
	}
	still := rc.Frame{Video: &clip[0]}
	if err := d.RefreshBackground(ctx, "other", time.Now(), still); err != rc.ErrDenied {
		t.Fatalf("wrong camera accepted: %v", err)
	}
	if err := d.RefreshBackground(ctx, "yard", time.Now(), still); err != nil {
		t.Fatal(err)
	}
	expect(privateMarker*65/100, privateMarker*65/100, true)
	if u, err := p.Snapshot("yard"); err != nil || u.State != rc.Sleeping || u.Motion {
		t.Fatalf("background changed proxy state: %s, motion=%t, %v", u.State, u.Motion, err)
	}
	if s := c.Stats(); s.Starts != 1 || s.Stops != 1 || s.Wakes != 1 || d.video.accepts.Load() != 3 {
		t.Fatalf("unexpected pulls or reconnects: %+v connections=%d", s, d.video.accepts.Load())
	}
}

func TestIndependentProfileOverrides(t *testing.T) {
	cfg := exampleConfig()
	cfg.InputDefaults = map[string]Video{"default": {Width: 640, Height: 360, BitrateKbps: 750}}
	src := &rc.StreamMeasurements{Width: 1920, Height: 1080, FPS: 25}
	for _, tc := range []struct {
		options Video
		want    Video
	}{
		{Video{}, Video{Width: 1920, Height: 1080, FPS: 25, BitrateKbps: 750}},
		{Video{FPS: 8}, Video{Width: 1920, Height: 1080, FPS: 8, BitrateKbps: 750}},
		{Video{Width: 640, Height: 360}, Video{Width: 640, Height: 360, FPS: 25, BitrateKbps: 750}},
		{Video{Width: 320, Height: 180, FPS: 5, BitrateKbps: 200}, Video{Width: 320, Height: 180, FPS: 5, BitrateKbps: 200}},
	} {
		cfg.Video = tc.options
		d, err := New("yard", cfg)
		if err != nil {
			t.Fatal(err)
		}
		p := d.profiles[0]
		if got, ready := p.calibrated(src); !ready || got != tc.want {
			t.Fatalf("%+v: got %+v ready=%v, want %+v", tc.options, got, ready, tc.want)
		}
		if _, ready := p.calibrated(&rc.StreamMeasurements{FPS: 25}); ready != (tc.options.Width != 0) {
			t.Errorf("incorrect readiness without a size for %+v", tc.options)
		}
		if _, ready := p.calibrated(&rc.StreamMeasurements{Width: 1920, Height: 1080}); ready != (tc.options.FPS != 0) {
			t.Errorf("incorrect readiness without FPS for %+v", tc.options)
		}
	}
	for _, bad := range []Video{{Width: 640}, {Height: 360}} {
		cfg.Video = bad
		if _, err := New("yard", cfg); err == nil {
			t.Error("accepted partial dimensions")
		}
	}
}
