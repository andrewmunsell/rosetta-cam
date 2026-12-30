package media

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
)

func TestTimelineAcrossRates(t *testing.T) {
	var c timeline90k
	if c.next(10) != 0 {
		t.Fatal("nonzero start")
	}
	for i, fps := range []int{10, 29, 30, 50, 60, 15, 5, 7, 10} {
		for n := 1; n <= fps; n++ {
			if got, want := c.next(fps), int64(i*90000+n*90000/fps); got != want {
				t.Fatalf("%d fps got %d want %d", fps, got, want)
			}
		}
	}
}

func TestFixedCalibration(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	p := NewPipeline(small, Acceleration{}, nil)
	frame := rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: picture.Live("yard", 1)}}
	p.Submit(frame)
	target := small
	target.FPS = 15
	measured, changed := false, 0
	stop := errors.New("end")
	var last int64
	steady := 0
	err := p.RunAdaptive(ctx, Timing{
		Calibration: func() (Config, bool) {
			if changed != 0 {
				t.Fatal("repeated calibration")
			}
			return target, measured
		},
		OnCalibration: func(c Config) error {
			if c != target || changed != 0 {
				t.Fatalf("unexpected calibration to %+v", c)
			}
			changed++
			return nil
		},
	}, func(au [][]byte, pts int64) error {
		if changed == 0 {
			if p.Stats().LiveFrames > 0 {
				measured = true
			}
			return nil
		}
		if steady == 0 && !h264.IsRandomAccess(au) {
			t.Fatal("calibration split a GOP")
		}
		if steady > 0 && pts-last != 6000 {
			t.Fatalf("expected steady 15 fps, got %d ticks", pts-last)
		}
		last = pts
		for _, n := range au {
			if n[0]&31 == 7 {
				var s h264.SPS
				if s.Unmarshal(n) != nil || int(s.FPS()) != 15 {
					t.Fatalf("wrong SPS after calibration %v", s.FPS())
				}
			}
		}
		steady++
		if steady == 8 {
			p.Submit(rc.Update{State: rc.Sleeping})
		}
		if steady == 30 {
			p.Submit(rc.Update{State: rc.Waking})
		}
		if steady == 35 {
			return stop
		}
		return nil
	})
	if err != stop || p.Stats().Starts != 1 || changed != 1 {
		t.Fatalf("fixed calibration stats %+v error %v", p.Stats(), err)
	}
}

func TestLiveProfileCalibration(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	target := Config{640, 360, 15, small.BitrateKbps}
	clip, err := encoded.Generate(ctx, rc.CodecH265, target.Width, target.Height, target.FPS, 190)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(small, Acceleration{}, nil)
	submit := func(i int) {
		v := clip[i]
		v.Sequence = uint64(i + 1)
		p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &v}})
	}
	submit(0)
	ready, changed := false, false
	var received int
	stop := errors.New("end")
	err = p.RunAdaptive(ctx, Timing{
		Dynamic: func() bool { return true },
		Calibration: func() (Config, bool) {
			if ready {
				t.Fatal("continued polling after calibration")
			}
			ready = p.Stats().LiveFrames != 0
			return target, ready
		},
		OnCalibration: func(c Config) error {
			if changed || c != target {
				t.Fatalf("unexpected calibration to %+v", c)
			}
			changed = true
			return nil
		},
	}, func(au [][]byte, _ int64) error {
		if !changed {
			return nil
		}
		if received == 0 {
			// The new IDR must reuse the latest decoded frame, without
			// waiting for a new keyframe or a second camera session.
			checkProfileIDR(t, au, target)
		}
		received++
		if received == 4 {
			return stop
		}
		submit(received)
		return nil
	})
	if err != stop || p.Stats().Starts != 1 || p.Stats().Failures != 0 || p.Stats().LiveFrames < 5 {
		t.Fatalf("live calibration: %v, stats %+v", err, p.Stats())
	}
}

func checkProfileIDR(t *testing.T, au [][]byte, want Config) {
	t.Helper()
	if !h264.IsRandomAccess(au) {
		t.Fatal("profile changed without an IDR")
	}
	for _, n := range au {
		if n[0]&31 == 7 {
			var s h264.SPS
			if err := s.Unmarshal(n); err != nil {
				t.Fatal(err)
			}
			if s.Width() != want.Width || s.Height() != want.Height || s.FPS() != float64(want.FPS) {
				t.Fatalf("got %dx%d at %v fps, want %+v", s.Width(), s.Height(), s.FPS(), want)
			}
			return
		}
	}
	t.Fatal("missing SPS")
}

func TestSourceClock(t *testing.T) {
	c := liveCadence{fps: 10, variable: true}
	for _, step := range []struct {
		tick, ms, want int64
	}{
		{90000, 0, 90000},
		{108000, 160, 104400},
		{117000, 320, 117000},
		{126000, 330, 126000},  // above profile rate
		{135000, 6000, 135000}, // discontinuity
		{144000, 0, 144000},    // source reset
		{153000, 0, 153000},    // no timestamp
		{162000, 800, 162000},  // outside local timing budget
	} {
		if got := c.timestamp(step.tick, result{timed: true, sample: time.Duration(step.ms) * time.Millisecond}); got != step.want {
			t.Fatalf("tick %d got %d want %d", step.tick, got, step.want)
		}
	}
}

func TestLiveProfileCeiling(t *testing.T) {
	for _, fps := range []int{5, 10, 15, 24, 29, 30, 50, 60} {
		c := liveCadence{fps: fps, variable: true}
		var last int64
		for i := range 120 {
			// A 15 fps input, occasional network bursts and a clock reset.
			ms := (i%45)*1000/15 + (i%3)*67
			tick := int64(i * 90000 / fps)
			got := c.timestamp(tick, result{sample: time.Duration(ms) * time.Millisecond, timed: true})
			if got > tick || i != 0 && got-last < int64(90000/fps) {
				t.Fatalf("%d fps tick %d advanced from %d to %d", fps, tick, last, got)
			}
			last = got
		}
	}
}

func TestLiveBurst(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	for i := range 2 {
		at := time.Duration(i) * 66 * time.Millisecond
		p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{
			Sequence: uint64(i + 1), PTS: at, DTS: at, Data: []byte{1, 2, 3},
		}}})
	}
	s := session{cadence: liveCadence{fps: 10, variable: true}, jobs: make(chan job, 1), results: make(chan result, 1), deadline: time.Now().Add(time.Second)}
	if s.cadence.keepLast(p.pending) {
		t.Fatal("buffering an input faster than the profile")
	}
	s.cadence.fps = 15
	s.step(p, time.Now(), false, true)
	if j := <-s.jobs; len(j.frames) != 1 || j.frames[0].Video.Sequence != 1 || len(p.pending) != 1 || p.bytes != 3 {
		t.Fatal("lost frames or bytes on burst")
	}
	s.results <- result{}
	s.step(p, time.Now(), false, true)
	if j := <-s.jobs; len(j.frames) != 1 || j.frames[0].Video.Sequence != 2 || len(p.pending) != 0 || p.bytes != 0 {
		t.Fatal("burst did not drain in order")
	}
}

func TestCadenceSafety(t *testing.T) {
	// A malformed SPS must not silence a profile.
	loop := []h264.AnnexB{{{0x67}, {0x68}, {0x65, 1}}, {{0x41, 2}}}
	card := statusCard{{loop: loop}, {loop: loop}}
	var s statusCadence
	for i := range 4 {
		if got := s.next(&card, true); len(got) == 0 || got[0][0] != loop[i%2][0][0] {
			t.Fatal("dropped fixed frames after an incompatible IDR")
		}
	}
	c := liveCadence{fps: 10, variable: true}
	for i := range 9 {
		c.observe(&result{}, true)
		if c.due(false) != (i == 8) || !c.due(true) {
			t.Fatalf("wrong live heartbeat at tick %d", i+1)
		}
	}
	c.observe(&result{}, false)
	if c.variable || !c.due(false) {
		t.Fatal("unknown reader did not restore fixed output")
	}
}

// Exercise the native HEVC decoder, H.264 encoder, cached and personalized
// cards on a single RTP timeline. Schedule input by tick, independently of
// publication, so sparse output must still notice the very next state change.
func TestAdaptiveTimeline(t *testing.T) {
	requireWorker(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	clip, err := encoded.Generate(ctx, rc.CodecH265, 320, 180, 5, 160)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(small, Acceleration{}, nil)
	var stream bytes.Buffer
	var frames, live, slept int
	var prev, lastLive, lastKey int64
	done := errors.New("done")
	tick := -1
	next := 12
	sent := 0
	err = p.RunAdaptive(ctx, Timing{Dynamic: func() bool {
		tick++
		if tick == 11 {
			p.Submit(rc.Update{State: rc.Waking})
		}
		if tick == next && sent < 8 {
			v := clip[sent%len(clip)]
			v.Sequence = uint64(sent + 1)
			v.PTS = time.Duration(sent) * 200 * time.Millisecond
			v.DTS = v.PTS
			p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &v}})
			sent++
			next += 2
		}
		return true
	}}, func(au [][]byte, pts int64) error {
		if frames > 0 && pts <= prev {
			t.Fatal("timestamps went backwards")
		}
		if frames < 3 && pts != []int64{0, 90000, 99000}[frames] {
			t.Fatalf("wrong idle or wake time %d at %d", pts, frames)
		}
		prev = pts
		frames++
		for _, n := range au {
			if n[0]&31 == 7 {
				var s h264.SPS
				if err := s.Unmarshal(n); err != nil || s.VUI != nil && s.VUI.TimingInfo != nil && s.VUI.TimingInfo.FixedFrameRateFlag {
					t.Fatal("invalid variable timing")
				}
			}
			stream.Write([]byte{0, 0, 0, 1})
			stream.Write(n)
		}
		if got := int(p.Stats().LiveFrames); got > live {
			if live > 0 && pts-lastLive != 18000 {
				t.Fatalf("expected 5 fps on 10 fps output, got delta %d at %d", pts-lastLive, got)
			}
			if h264.IsRandomAccess(au) {
				lastKey = pts
			}
			if lastKey == 0 || pts-lastKey >= 90000 {
				t.Fatal("missed live keyframe deadline")
			}
			lastLive, live = pts, got
			if live == 8 {
				p.Submit(rc.Update{State: rc.Sleeping})
			}
		} else if live > 0 {
			if !h264.IsRandomAccess(au) {
				t.Fatal("unexpected inter picture in static stream")
			}
			if slept == 0 && pts-lastLive != 9000 {
				t.Fatal("sleep transition was delayed")
			}
			slept++
			if slept == 3 {
				return done
			}
		}
		return nil
	})
	if !errors.Is(err, done) || sent != 8 || live != 8 || p.Stats().Starts != 1 {
		t.Fatalf("input=%d live=%d %v %+v", sent, live, err, p.Stats())
	}
	decode := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-threads", "1", "-f", "h264", "-i", "pipe:0", "-fps_mode", "passthrough", "-pix_fmt", "gray", "-threads", "1", "-f", "rawvideo", "pipe:1")
	decode.Stdin = &stream
	out, err := decode.Output()
	if err != nil || len(out) != frames*small.Width*small.Height {
		t.Fatalf("one decoder could not follow %d frames: %v", frames, err)
	}
}
