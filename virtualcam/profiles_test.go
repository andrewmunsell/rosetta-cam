package virtualcam

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/url"
	"slices"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
	"rosettacam/testkit/sim"
)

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
	}
	expect := func(live bool) {
		t.Helper()
		for i, reader := range readers {
			profile := d.profiles[i]
			pixels := make([]byte, profile.Width*profile.Height)
			target := map[string]int{"detail": 216, "tile": 104, "main": 104}[profile.token]
			for consecutive := 0; consecutive < 3; {
				if _, err := io.ReadFull(reader, pixels); err != nil {
					t.Fatalf("profile %s, live %t: %v", profile.token, live, err)
				}
				v := int(pixels[(profile.Height/2)*profile.Width+profile.Width/2])
				if live && v >= target-10 && v <= target+10 || !live && v < 70 {
					consecutive++
				} else {
					consecutive = 0
				}
			}
		}
	}
	expect(false)
	if c.Stats().Starts != 0 {
		t.Fatal("passive profile access woke camera")
	}
	if err := p.Wake("yard", 15*time.Second); err != nil {
		t.Fatal(err)
	}
	expect(true)
	if err := p.Release("yard"); err != nil {
		t.Fatal(err)
	}
	expect(false)
	if s := c.Stats(); s.Starts != 1 || s.Stops != 1 || s.Wakes != 1 || d.video.accepts.Load() != 3 {
		t.Fatalf("unexpected pulls or reconnects: %+v connections=%d", s, d.video.accepts.Load())
	}
}
