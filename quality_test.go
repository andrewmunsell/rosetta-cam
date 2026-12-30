package rosettacam_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/sim"
)

type qualityFrame struct {
	quality string
	frame   rc.Frame
}

type qualityCamera struct {
	*sim.Camera
	input chan qualityFrame
	pulls [][]string
	stops int
}

func (c *qualityCamera) Qualities() []string { return []string{"low", "high", "preview"} }

func (c *qualityCamera) StreamQualities(ctx context.Context, _ rc.OpenMode, qualities []string, emit func(string, rc.Frame)) error {
	c.pulls = append(c.pulls, slices.Clone(qualities))
	defer func() { c.stops++ }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f := <-c.input:
			emit(f.quality, f.frame)
		}
	}
}

func TestQualityValidationAndDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &qualityCamera{Camera: sim.NewCamera("yard", sim.CameraConfig{})}
		cfg := rc.Config{Cameras: map[string]rc.Camera{
			"yard": {Adapter: c}, "other": {Adapter: struct{ rc.CameraAdapter }{sim.NewCamera("other", sim.CameraConfig{})}},
		}, Recorders: map[string]rc.Recorder{}}
		r := sim.NewRecorder(32)
		for _, tc := range []struct{ cameras, qualities []string }{
			{[]string{"yard", "other"}, []string{"low"}},
			{[]string{"other"}, []string{"high"}},
			{[]string{"yard"}, []string{"low", "low"}},
			{[]string{"yard"}, []string{"high", "unsupported"}},
			{[]string{"yard"}, []string{""}},
		} {
			cfg.Recorders["viewer"] = rc.Recorder{Adapter: r, Cameras: tc.cameras, Qualities: tc.qualities}
			if !errors.Is(cfg.Validate(), rc.ErrInvalid) {
				t.Fatalf("accepted %+v", tc)
			}
		}
		cfg.Recorders["viewer"] = rc.Recorder{Adapter: r, Cameras: []string{"yard"}, Qualities: []string{rc.DefaultQuality}}
		p := open(t, cfg)
		defer p.Close()
		must(t, p.Wake("yard", sec))
		if u := check(t, p, "yard", rc.Live, false); u.Quality != rc.DefaultQuality || len(c.pulls) != 0 || c.Stats().Starts != 1 {
			t.Fatal("default-only binding must use Stream")
		}
	})
}

func TestQualityRoutingAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &qualityCamera{Camera: sim.NewCamera("yard", sim.CameraConfig{}), input: make(chan qualityFrame)}
		both, low, monitor := sim.NewRecorder(128), sim.NewRecorder(128), sim.NewRecorder(128)
		p := open(t, rc.Config{
			Cameras: map[string]rc.Camera{"yard": {Adapter: c}},
			Recorders: map[string]rc.Recorder{
				"a":       {Adapter: both, Cameras: []string{"yard"}, Qualities: []string{"high", "low"}},
				"b":       {Adapter: low, Cameras: []string{"yard"}, Qualities: []string{"low"}},
				"monitor": {Adapter: monitor, Cameras: []string{"yard"}},
			},
			Policy: rc.Policy{FirstFrameTimeout: sec, StallTimeout: sec, MotionHold: 4 * sec},
		})
		defer p.Close()
		expect := func(r *sim.Recorder, quality string, state rc.State, motion bool) rc.Update {
			t.Helper()
			synctest.Wait()
			u, err := r.Snapshot("yard")
			must(t, err)
			if u.Quality != quality || u.State != state || u.Motion != motion {
				t.Fatalf("got %s %s motion=%t, want %s %s motion=%t", u.Quality, u.State, u.Motion, quality, state, motion)
			}
			return u
		}
		send := func(q string, f rc.Frame) {
			t.Helper()
			c.input <- qualityFrame{q, f}
			synctest.Wait()
		}
		must(t, c.Motion(true))
		expect(both, "high", rc.Waking, true)
		if len(c.pulls) != 1 || !slices.Equal(c.pulls[0], []string{"high", "low"}) {
			t.Fatalf("unexpected upstream requests %v", c.pulls)
		}
		// An unselected alias and a delta referencing another track's IDR
		// are both dropped. The selected track has its own sequence space.
		idr := packet(rc.CodecH264, avcHeader+avcIDR)
		delta := packet(rc.CodecH264, avcP)
		send("preview", idr)
		send("low", idr)
		send("high", delta)
		expect(monitor, "high", rc.Waking, true)
		if u := expect(low, "low", rc.Live, true); u.Frame.Video.Sequence != 1 {
			t.Fatal("low sequence")
		}
		time.Sleep(600 * time.Millisecond)
		send("low", delta)
		time.Sleep(400 * time.Millisecond)
		if u := expect(both, "high", rc.Unavailable, true); u.Fault != "first_frame_timeout" {
			t.Fatal(u.Fault)
		}
		send("high", packet(rc.CodecH265, hevcHeader+hevcIDR))
		send("low", packet(rc.CodecH264, "000001"))
		send("low", delta)
		send("high", packet(rc.CodecH265, hevcP))
		if u := expect(monitor, "high", rc.Live, true); u.Frame.Video.Sequence != 2 || u.Frame.Video.Codec != rc.CodecH265 {
			t.Fatal("mixed decoder chains")
		}
		if u := expect(low, "low", rc.Live, true); u.Frame.Video.Sequence != 2 {
			t.Fatal("accepted a damaged sequence")
		}
		send("low", idr)
		if u := expect(low, "low", rc.Live, true); u.Frame.Video.Sequence != 4 {
			t.Fatal("missing sequence gap")
		}
		time.Sleep(600 * time.Millisecond)
		send("high", packet(rc.CodecH265, hevcP))
		time.Sleep(400 * time.Millisecond)
		send("low", delta)
		if u := expect(low, "low", rc.Unavailable, true); u.Fault != "stalled" || u.Frame.Video != nil {
			t.Fatal("stalled input retained video")
		}
		expect(monitor, "high", rc.Live, true)
		send("low", idr)
		must(t, c.Motion(false))
		expect(low, "low", rc.Live, false)
		expect(monitor, "high", rc.Live, false)
		must(t, c.Offline(true))
		expect(low, "low", rc.Unavailable, false)
		expect(monitor, "high", rc.Unavailable, false)
		if len(c.pulls) != 1 || c.stops != 1 {
			t.Fatal("expected one shared pull and one stop")
		}
		for _, rec := range []struct {
			r       *sim.Recorder
			allowed []string
		}{
			{low, []string{"low"}}, {monitor, []string{"high"}}, {both, []string{"high", "low"}},
		} {
			var seq uint64
			seen := map[string]bool{}
			for _, u := range rec.r.History("yard") {
				if u.Sequence <= seq || !slices.Contains(rec.allowed, u.Quality) {
					t.Fatalf("foreign or unordered update %d %s", u.Sequence, u.Quality)
				}
				seq = u.Sequence
				if u.State == rc.Live && u.Motion {
					seen[u.Quality] = true
				}
			}
			if len(seen) != len(rec.allowed) {
				t.Fatalf("missing alarm or video for %v", rec.allowed)
			}
		}
	})
}

type clockedRecorder struct{ *sim.Recorder }

func (clockedRecorder) StatusChangesOnly() bool { return true }

func TestQualityJPEGClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &qualityCamera{Camera: sim.NewCamera("yard", sim.CameraConfig{}), input: make(chan qualityFrame)}
		r := sim.NewRecorder(16)
		live := clockedRecorder{sim.NewRecorder(16)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}}, Recorders: map[string]rc.Recorder{
			"r":    {Adapter: r, Cameras: []string{"yard"}, Qualities: []string{"high", rc.DefaultQuality}},
			"live": {Adapter: live, Cameras: []string{"yard"}, Qualities: []string{"high", rc.DefaultQuality}},
		}})
		defer p.Close()
		must(t, p.Wake("yard", sec))
		for i := range 2 {
			for _, q := range []string{"high", rc.DefaultQuality} {
				c.input <- qualityFrame{q, rc.Frame{JPEG: picture.Live(q, uint64(i))}}
			}
			synctest.Wait()
			if got := len(live.History("yard")); got != 6+2*i {
				t.Fatalf("self-clocked recorder missed source JPEGs before the first tick: %d updates", got)
			}
			time.Sleep(50 * time.Millisecond)
		}
		synctest.Wait()
		if got := len(live.History("yard")); got != 8 {
			t.Fatalf("policy tick repeated source JPEGs: %d updates", got)
		}
		h := r.History("yard")
		if len(h) != 8 {
			t.Fatalf("expected sleeping, waking, first and clocked live frame on each input, got %d updates", len(h))
		}
		for i, q := range []string{"high", rc.DefaultQuality} {
			if u := h[len(h)-2+i]; u.Quality != q || !bytes.Equal(u.Frame.JPEG, picture.Live(q, 1)) {
				t.Fatalf("wrong clocked frame for %q", q)
			}
		}
		time.Sleep(900 * time.Millisecond)
		check(t, p, "yard", rc.Sleeping, false)
		h = r.History("yard")
		for _, u := range h[len(h)-2:] {
			if u.State != rc.Sleeping {
				t.Fatal("missing sleeping transition")
			}
		}
	})
}

type measuringRecorder struct {
	*sim.Recorder
	request rc.MeasurementRequest
}

func (r measuringRecorder) MeasureStream(_, _ string) rc.MeasurementRequest { return r.request }

func TestSharedStreamMeasurements(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &qualityCamera{Camera: sim.NewCamera("yard", sim.CameraConfig{}), input: make(chan qualityFrame)}
		sizes := measuringRecorder{sim.NewRecorder(64), rc.MeasureResolution}
		rates := measuringRecorder{sim.NewRecorder(64), rc.MeasureFrameRate}
		p := open(t, rc.Config{
			Cameras: map[string]rc.Camera{"yard": {Adapter: c}},
			Recorders: map[string]rc.Recorder{
				"sizes": {Adapter: sizes, Cameras: []string{"yard"}, Qualities: []string{"high", "low"}},
				"rates": {Adapter: rates, Cameras: []string{"yard"}, Qualities: []string{"high"}},
			},
		})
		defer p.Close()
		large := rc.Frame{JPEG: picture.SlateAt("Camera", 640, 360)}
		small := rc.Frame{JPEG: picture.SlateAt("Camera", 160, 90)}
		feed := func(n int, step time.Duration, first, rest rc.Frame) {
			t.Helper()
			must(t, p.Wake("yard", 5*sec))
			for i := range n {
				f := rest
				if i == 0 {
					f = first
				}
				c.input <- qualityFrame{"high", f}
				c.input <- qualityFrame{"low", small}
				time.Sleep(step)
			}
			must(t, p.Release("yard"))
			synctest.Wait()
		}
		// Ignore a partial rate sample. Measure the two qualities
		// independently and never follow a later, larger stream.
		feed(3, 50*time.Millisecond, small, small)
		if u, ok := rates.Latest("yard"); !ok || u.Measured != (rc.StreamMeasurements{}) {
			t.Fatal("published a partial sample")
		}
		feed(15, 100*time.Millisecond, large, small)
		feed(20, 50*time.Millisecond, rc.Frame{JPEG: picture.SlateAt("Camera", 800, 600)}, small)
		want := map[string]rc.StreamMeasurements{
			"high": {Width: 640, Height: 360, FPS: 10},
			"low":  {Width: 160, Height: 90},
		}
		for _, r := range []measuringRecorder{sizes, rates} {
			seenLow := false
			for _, u := range r.History("yard") {
				if u.Quality == "low" && u.Measured == want["low"] {
					seenLow = true
				}
				if u.Measured != (rc.StreamMeasurements{}) && u.Measured != want[u.Quality] {
					t.Fatalf("mixed or partial %q result %+v", u.Quality, u.Measured)
				}
			}
			if seenLow != (r == sizes) {
				t.Fatal("incorrect low quality measurement routing")
			}
			if u, err := r.Snapshot("yard"); err != nil || u.Measured != want["high"] {
				t.Fatalf("missing shared measurement on %s: %+v (%v)", u.Quality, u.Measured, err)
			}
		}
	})
}
