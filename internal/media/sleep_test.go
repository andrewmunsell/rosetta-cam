package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
)

func TestSleepCardEncoder(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	photo := picture.Live("yard", 17)
	k := profile{Config: small, backend: "intel", device: "/dev/dri/renderD9999"}
	if _, err := buildViewCards(ctx, k, photo, false, ""); err == nil {
		t.Fatal("strict Intel silently fell back")
	}
	check := func(fallback bool) {
		t.Helper()
		pair, err := buildViewCards(ctx, k, photo, fallback, "SINCE 2026-12-29 19:03:02")
		if err != nil {
			t.Fatal(err)
		}
		for _, card := range []statusCard{pair.sleeping, pair.waking} {
			for _, c := range card {
				if len(c.loop) != small.FPS {
					t.Fatal("incomplete loop")
				}
				idr := false
				for _, n := range c.loop[0] {
					idr = idr || n[0]&31 == 5
				}
				if !idr {
					t.Fatal("sleep loop did not begin with an IDR")
				}
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(c.jpeg))
				if err != nil || cfg.Width != small.Width || cfg.Height != small.Height {
					t.Fatal("invalid snapshot")
				}
			}
		}
	}
	check(true)
	if device := os.Getenv("ROSETTA_INTEL_TEST"); device != "" {
		k.device = device
		check(false)
	}
}

// Include a final frame after the last live tick. The generic sleep loop is
// shared, but two pipelines must never display one another's scenes.
func TestSleepCardIsolation(t *testing.T) {
	requireWorker(t)
	t.Setenv("TZ", "America/Los_Angeles")
	t.Setenv(layoutEnv, "%m/%d/%Y %I:%M %p %Z")
	at := time.Date(2026, 12, 30, 3, 3, 2, 0, time.UTC)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	k := profile{Config: small, backend: "software"}
	cards, release, err := acquire(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	original := bytes.Clone(bytes.Join(cards[rc.Sleeping][0].loop[0], nil))
	blue := picture.SlateAt("Camera sleeping", small.Width, small.Height)
	yard := NewPipeline(small, Acceleration{}, nil)
	other := NewPipeline(small, Acceleration{}, nil)
	yard.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: picture.Live("yard", 1)}})
	var seen *viewCards
	ended := false
	loops := 0
	err = yard.Run(ctx, func(au [][]byte, pts int64) error {
		if !ended && yard.Stats().LiveFrames > 0 {
			ended = true
			// White synthetic final picture is distinguishable from the
			// harbor, and arrives with no intervening encoder tick.
			yard.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: solidJPEG(t, 230)}})
			yard.Submit(rc.Update{State: rc.Sleeping, At: at})
			yard.Submit(rc.Update{State: rc.Sleeping, At: at.Add(time.Minute)})
			return nil
		}
		yard.mu.Lock()
		card := yard.personal
		playback := yard.status
		phase := playback.phase
		yard.mu.Unlock()
		if card == nil {
			return nil
		}
		if seen == nil {
			if playback.card != &card.sleeping {
				return nil
			}
			seen = card
			if !bytes.Equal(other.Snapshot(), blue) || !bytes.Equal(original, bytes.Join(cards[rc.Sleeping][0].loop[0], nil)) {
				t.Fatal("private card contaminated another output")
			}
			im, err := jpeg.Decode(bytes.NewReader(yard.Snapshot()))
			if err != nil {
				t.Fatal(err)
			}
			r, _, _, _ := im.At(50, 90).RGBA()
			if r>>8 < 136 || r>>8 > 162 {
				t.Fatalf("wrong final image: %d", r>>8)
			}
			// The native decoder can round the gray background differently.
			// Compare the white lettering to an independently timed card.
			want := picture.RenderSleepingSince(nil, small.Width, small.Height, "SINCE 12/29/2026 07:03 PM PST")
			for y := 2 * small.Height / 3; y < small.Height; y++ {
				for x := range small.Width {
					got, _, _, _ := im.At(x, y).RGBA()
					if (got>>8 > 200) != (want.RGBAAt(x, y).R > 200) {
						t.Fatalf("incorrect local sleep timestamp at %d,%d", x, y)
					}
				}
			}
		}
		if loops <= 2*small.FPS {
			if seen != card || &au[0][0] != &card.sleeping[phase].loop[playback.index-1][0][0] {
				t.Fatal("sleep replay was rebuilt or not keyframe aligned")
			}
			loops++
			if loops > 2*small.FPS {
				yard.Submit(rc.Update{State: rc.Waking})
			}
			return nil
		}
		if &au[0][0] != &card.waking[phase].loop[0][0][0] || !bytes.Equal(yard.Snapshot(), card.waking[phase].jpeg) {
			t.Fatal("waking did not switch to the cached personal keyframe and snapshot")
		}
		wake, err := jpeg.Decode(bytes.NewReader(yard.Snapshot()))
		if err != nil {
			t.Fatal(err)
		}
		r, _, _, _ := wake.At(50, 90).RGBA()
		if r>>8 < 136 || r>>8 > 162 || bytes.Equal(card.waking[phase].jpeg, card.sleeping[phase].jpeg) {
			t.Fatal("wrong waking picture")
		}
		other.Submit(rc.Update{State: rc.Waking})
		if !bytes.Equal(other.Snapshot(), picture.SlateAt("Waking camera", small.Width, small.Height)) {
			t.Fatal("private waking view leaked")
		}
		yard.Submit(rc.Update{State: rc.Unavailable})
		if !bytes.Equal(yard.Snapshot(), cards[rc.Unavailable][phase].jpeg) {
			t.Fatal("outage uses a personal image")
		}
		yard.Submit(rc.Update{State: rc.Sleeping})
		if !bytes.Equal(yard.Snapshot(), seen.sleeping[phase].jpeg) {
			t.Fatal("failed wake lost the last image")
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || loops <= 2*small.FPS || yard.Stats().Starts != 1 {
		t.Fatalf("loop failed: %v, %d frames", err, loops)
	}
	if !bytes.Equal(yard.Snapshot(), blue) {
		t.Fatal("image retained after shutdown")
	}
}

func solidJPEG(t *testing.T, v uint8) []byte {
	t.Helper()
	im := image.NewGray(image.Rect(0, 0, 480, 270))
	for i := range im.Pix {
		im.Pix[i] = v
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSleepTimeTracksTransitions(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	base := time.Date(2026, 12, 30, 3, 3, 2, 0, time.UTC)
	p.Submit(rc.Update{State: rc.Sleeping, At: base})
	if p.ending != nil {
		t.Fatal("cold start fabricated a sleep event")
	}
	photo := solidJPEG(t, 180)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: photo}})
	p.Submit(rc.Update{State: rc.Unavailable, At: base.Add(time.Second)})
	if p.ending == nil || !p.ending.since.IsZero() {
		t.Fatal("outage counted as sleep")
	}
	// Simulate an input that has already ended before startup completes.
	at := base.Add(30 * time.Second)
	p.Submit(rc.Update{State: rc.Sleeping, At: at})
	p.Submit(rc.Update{State: rc.Waking})
	p.Submit(rc.Update{State: rc.Sleeping, At: at.Add(time.Second)})
	p.views = make(chan lastView, 1)
	p.queueIfReady()
	if len(p.views) != 1 || !(<-p.views).since.Equal(at) {
		t.Fatal("lost the first transition while preparing media")
	}
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: photo}})
	at = at.Add(time.Hour)
	p.Submit(rc.Update{State: rc.Sleeping, At: at})
	if len(p.views) != 1 || !(<-p.views).since.Equal(at) {
		t.Fatal("new session did not refresh timestamp")
	}
}

func TestCaptureOrdering(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	p.views = make(chan lastView, 1)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{}, JPEG: picture.Slate("Live video")}})
	p.Submit(rc.Update{State: rc.Sleeping})
	if v := <-p.views; len(v.image) != 0 || v.since.IsZero() {
		t.Fatal("expected a timestamp on blue without capturing the synthetic preview")
	}
	first, second := solidJPEG(t, 64), solidJPEG(t, 192)
	for _, data := range [][]byte{first, second} {
		p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{}, JPEG: data}})
		p.Submit(rc.Update{State: rc.Sleeping})
	}
	p.offerView(lastView{epoch: 1, image: first})
	if v := <-p.views; !bytes.Equal(v.image, second) {
		t.Fatal("stale view replaced newer snapshot")
	}
}
