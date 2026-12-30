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
	k := profile{small, "intel", "/dev/dri/renderD9999"}
	if _, err := makeSleepCard(ctx, k, photo, false); err == nil {
		t.Fatal("strict Intel silently fell back")
	}
	check := func(fallback bool) {
		t.Helper()
		c, err := makeSleepCard(ctx, k, photo, fallback)
		if err != nil {
			t.Fatal(err)
		}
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
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	k := profile{small, "software", ""}
	cards, release, err := acquire(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	original := bytes.Clone(bytes.Join(cards[rc.Sleeping][0], nil))
	blue := picture.SlateAt("Camera sleeping", small.Width, small.Height)
	yard := NewPipeline(small, Acceleration{}, nil)
	other := NewPipeline(small, Acceleration{}, nil)
	yard.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: picture.Live("yard", 1)}})
	var seen *sleepCard
	ended := false
	loops := 0
	err = yard.Run(ctx, func(au [][]byte, pts int64) error {
		if !ended && yard.Stats().LiveFrames > 0 {
			ended = true
			// White synthetic final picture is distinguishable from the
			// harbor, and arrives with no intervening encoder tick.
			yard.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: solidJPEG(t, 230)}})
			yard.Submit(rc.Update{State: rc.Sleeping})
			return nil
		}
		yard.mu.Lock()
		card := yard.sleeping
		yard.mu.Unlock()
		if card == nil {
			return nil
		}
		if seen == nil {
			if &au[0][0] != &card.loop[0][0][0] {
				return nil
			}
			seen = card
			if !bytes.Equal(other.Snapshot(), blue) || !bytes.Equal(original, bytes.Join(cards[rc.Sleeping][0], nil)) {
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
		}
		if seen != card || &au[0][0] != &card.loop[loops%small.FPS][0][0] {
			t.Fatal("sleep replay was rebuilt or not keyframe aligned")
		}
		loops++
		if loops > small.FPS {
			yard.Submit(rc.Update{State: rc.Waking})
			if !bytes.Equal(yard.Snapshot(), picture.SlateAt("Waking camera", small.Width, small.Height)) {
				t.Fatal("waking uses a personal image")
			}
			yard.Submit(rc.Update{State: rc.Unavailable})
			if !bytes.Equal(yard.Snapshot(), picture.SlateAt("Unavailable", small.Width, small.Height)) {
				t.Fatal("outage uses a personal image")
			}
			yard.Submit(rc.Update{State: rc.Sleeping})
			if !bytes.Equal(yard.Snapshot(), seen.jpeg) {
				t.Fatal("failed wake lost the last image")
			}
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || loops <= small.FPS || yard.Stats().Starts != 1 {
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

func TestCaptureOrdering(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	p.views = make(chan lastView, 1)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{}, JPEG: picture.Slate("Live video")}})
	p.Submit(rc.Update{State: rc.Sleeping})
	if len(p.views) != 0 {
		t.Fatal("captured synthetic preview")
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
