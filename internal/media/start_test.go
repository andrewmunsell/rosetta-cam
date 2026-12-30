package media

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
)

func TestFirstPictureTrace(t *testing.T) {
	requireWorker(t)
	var out bytes.Buffer
	original := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(original)
	for _, enabled := range []string{"", "1"} {
		t.Setenv("ROSETTA_CAM_TRACE_PERFORMANCE", enabled)
		out.Reset()
		p := NewPipeline(small, Acceleration{}, nil)
		at := time.Now()
		p.Submit(rc.Update{State: rc.Waking, At: at.Add(-2 * time.Second)})
		p.Submit(rc.Update{Camera: "sensitive-alias", State: rc.Live, At: at, Frame: rc.Frame{JPEG: picture.Live("demo", 1)}})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := p.Run(ctx, func(_ [][]byte, _ int64) error {
			if p.Stats().LiveFrames == 3 {
				cancel()
			}
			return nil
		})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		trace := out.String()
		if enabled == "" && strings.Contains(trace, "perf ") {
			t.Fatal("traced without opt-in")
		}
		if enabled != "" && (strings.Count(trace, "perf output=") != 1 ||
			!strings.Contains(trace, "source_ms=2000 ") || !strings.Contains(trace, "publish_ms=") ||
			strings.Contains(trace, "sensitive-alias")) {
			t.Fatal("expected one anonymous timing per live transition")
		}
	}
}

func TestLiveOnNextTick(t *testing.T) {
	requireWorker(t)
	cfg := small
	cfg.FPS = 1
	clip, err := encoded.Generate(t.Context(), rc.CodecH265, 320, 180, 15, 224)
	if err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]rc.Frame{
		"JPEG": {JPEG: picture.Live("yard", 1)},
		"HEVC": {Video: &clip[0]},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			p := NewPipeline(cfg, Acceleration{}, nil)
			stop := errors.New("first live frame")
			err := p.Run(ctx, func(au [][]byte, pts int64) error {
				if pts == 0 {
					p.Submit(rc.Update{State: rc.Live, Frame: f})
					return nil
				}
				s := p.Stats()
				if pts != 90000 || s.CachedFrames != 1 || s.LiveFrames != 1 || s.Starts != 1 || !h264.IsRandomAccess(au) {
					t.Errorf("expected an independent live frame on the next tick, pts=%d stats=%+v", pts, s)
				}
				return stop
			})
			if err != stop {
				t.Fatal(err)
			}
		})
	}
}

func TestFirstPictureBurstAndReplay(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	for i := range 3 {
		p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{
			Sequence: uint64(i + 1), Keyframe: i == 0, Data: make([]byte, i+1),
		}}})
	}
	s := session{jobs: make(chan job, 1), results: make(chan result, 1), deadline: time.Now().Add(time.Second)}
	s.enqueue(p, 1, true)
	first := <-s.jobs
	if len(first.frames) != 1 || first.frames[0].Video.Sequence != 1 || p.bytes != 5 || s.initialBytes != 1 {
		t.Fatal("first output skipped ahead in the burst")
	}
	s.results <- result{err: errors.New("hardware decoder failed")}
	s.step(p, time.Now(), true, false)
	if len(p.pending) != 3 || p.bytes != 6 {
		t.Fatal("broken fallback byte budget")
	}
	for i, f := range p.pending {
		if f.Video.Sequence != uint64(i+1) {
			t.Fatal("replay reordered an input")
		}
	}
}
