package rosettacam_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/sim"
)

// This recorder deliberately knows nothing about ONVIF or the camera brand.
type backgroundSink struct {
	*sim.Recorder
	photos chan rc.Frame
}

func (s backgroundSink) RefreshBackground(_ context.Context, _ string, _ time.Time, f rc.Frame) error {
	s.photos <- f
	return nil
}

type autoSink struct{ backgroundSink }

func (autoSink) MeasureStream(_, _ string) rc.MeasurementRequest {
	return rc.MeasureFrameRate | rc.MeasureResolution
}

func (backgroundSink) MeasureStream(_, _ string) rc.MeasurementRequest {
	return rc.MeasureResolution
}

func (c *packetSource) CaptureSnapshot(ctx context.Context, samples rc.StreamSamples) (rc.Frame, error) {
	return rc.SnapshotFromStream(ctx, c, samples)
}

func TestLiveRateResetsOnPacketLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame)}
		cfg, sink := scheduleConfig(c)
		cfg.Recorders["cards"] = rc.Recorder{Adapter: autoSink{sink}, Cameras: []string{"a"}}
		p := open(t, cfg)
		defer p.Close()
		must(t, p.Wake("a", 5*sec))
		key := packet(rc.CodecH264, avcHeader+avcIDR)
		for i := range 21 {
			if i == 8 {
				c.input <- packet(rc.CodecH264, "00")
			}
			c.input <- key
			time.Sleep(100 * time.Millisecond)
			fps := check(t, p, "a", rc.Live, false).Measured.FPS
			if i < 20 && fps != 0 || i == 20 && fps != 10 {
				t.Fatalf("frame %d: got %d fps across a broken prediction chain", i, fps)
			}
		}
	})
}

func TestSnapshotCountsIdenticalJPEGCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame)}
		cfg, sink := scheduleConfig(c, "* * * * *")
		cfg.Recorders["cards"] = rc.Recorder{Adapter: autoSink{sink}, Cameras: []string{"a"}}
		p := open(t, cfg)
		defer p.Close()
		nextMinute()
		// The scene never changes. The camera still emits five pictures
		// per second while the proxy's output clock ticks only once.
		still := rc.Frame{JPEG: picture.SlateAt("Camera", 480, 640)}
		for range 13 {
			c.input <- still
			time.Sleep(200 * time.Millisecond)
		}
		u := check(t, p, "a", rc.Sleeping, false)
		if u.Measured.FPS != 5 || u.Measured.Width != 480 || u.Measured.Height != 640 || len(sink.photos) != 1 {
			t.Fatalf("got %d fps and %d captures", u.Measured.FPS, len(sink.photos))
		}
	})
}

func TestSnapshotKeepsStillIfSamplingStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame, 1)}
		cfg, sink := scheduleConfig(c, "* * * * *")
		cfg.Recorders["cards"] = rc.Recorder{Adapter: autoSink{sink}, Cameras: []string{"a"}}
		cfg.Policy.FirstFrameTimeout = 2 * sec
		p := open(t, cfg)
		defer p.Close()
		still := picture.Live("a", 1)
		c.input <- rc.Frame{JPEG: still}
		nextMinute()
		time.Sleep(2 * sec)
		u := check(t, p, "a", rc.Sleeping, false)
		if u.Measured != (rc.StreamMeasurements{}) || len(sink.photos) != 1 || !bytes.Equal((<-sink.photos).JPEG, still) {
			t.Fatal("stalled sample lost its first picture or applied a partial rate")
		}
	})
}

func TestScheduledVideoCalibration(t *testing.T) {
	const interval = time.Second / 15
	for _, liveFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := sim.NewCamera("a", sim.CameraConfig{
				Interval: interval,
				Clip: func(context.Context) ([]rc.VideoPacket, error) {
					key := *packet(rc.CodecH264, avcHeader+avcIDR).Video
					key.Keyframe = true
					return []rc.VideoPacket{key, *packet(rc.CodecH264, avcP).Video}, nil
				},
			})
			cfg, sink := scheduleConfig(c, "* * * * *")
			cfg.Recorders["cards"] = rc.Recorder{Adapter: autoSink{sink}, Cameras: []string{"a"}}
			p := open(t, cfg)
			defer p.Close()
			if liveFirst {
				must(t, p.Wake("a", 2*sec))
				time.Sleep(3 * sec)
			}
			before := check(t, p, "a", rc.Sleeping, false)
			want := rc.StreamMeasurements{Width: 64, Height: 64, FPS: 15}
			for i := range 2 {
				start := c.Stats()
				nextMinute() // The first picture arrives at the scheduled instant.
				frames := 1
				if !liveFirst && i == 0 {
					// One picture short of a stable estimate, nothing can be
					// published and the video pull must still be active.
					time.Sleep(11 * interval)
					u := check(t, p, "a", rc.Sleeping, false)
					if u.Measured != (rc.StreamMeasurements{}) || !c.Stats().Active || len(sink.photos) != 0 {
						t.Fatal("committed an incomplete sample")
					}
					time.Sleep(interval)
					frames = 13
				}
				u := check(t, p, "a", rc.Sleeping, false)
				s := c.Stats()
				if s.Active || s.Stops != start.Stops+1 || s.Frames-start.Frames != frames {
					t.Fatalf("live first %t, refresh %d: expected one pull of %d frames, got %+v -> %+v", liveFirst, i, frames, start, s)
				}
				if u.Measured != want || len(sink.photos) != i+1 {
					t.Fatalf("refresh %d: measured %+v, got %d photos", i, u.Measured, len(sink.photos))
				}
			}
			for _, u := range sink.History("a") {
				if u.Sequence <= before.Sequence {
					continue
				}
				if u.State != rc.Sleeping || u.Motion || u.Frame.Video != nil || !bytes.Equal(u.Frame.JPEG, before.Frame.JPEG) {
					t.Fatal("snapshot sampling exposed a private frame or wake")
				}
			}
		})
	}
}

func scheduleConfig(c rc.CameraAdapter, rules ...string) (rc.Config, backgroundSink) {
	sink := backgroundSink{sim.NewRecorder(200), make(chan rc.Frame, 8)}
	return rc.Config{
		Cameras:   map[string]rc.Camera{"a": {Adapter: c, SnapshotSchedule: rules}},
		Recorders: map[string]rc.Recorder{"cards": {Adapter: sink, Cameras: []string{"a"}}},
		Policy:    rc.Policy{Interval: time.Second},
	}, sink
}

func nextMinute() {
	now := time.Now()
	time.Sleep(now.Truncate(time.Minute).Add(time.Minute).Sub(now))
	synctest.Wait()
}

func TestPrivateSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("a", sim.CameraConfig{Latency: 2 * sec})
		first, second := time.Now().Add(time.Minute).Minute(), time.Now().Add(2*time.Minute).Minute()
		cfg, sink := scheduleConfig(c, fmt.Sprintf("%d * * * *", second), fmt.Sprintf("%d,%d * * * *", first, second))
		monitor := sim.NewRecorder(200)
		cfg.Recorders["monitor"] = rc.Recorder{Adapter: monitor, Cameras: []string{"a"}}
		p := open(t, cfg)
		defer p.Close()
		initial := check(t, p, "a", rc.Sleeping, false)
		if c.Stats().Starts != 0 {
			t.Fatal("schedule woke on startup")
		}
		for i := 1; i <= 2; i++ {
			nextMinute()
			check(t, p, "a", rc.Sleeping, false)
			if !c.Stats().Active {
				t.Fatal("missed scheduled wake")
			}
			time.Sleep(3 * sec)
			check(t, p, "a", rc.Sleeping, false)
			if s := c.Stats(); s.Wakes != i || s.Frames != i || s.Stops != i || s.Active {
				t.Fatalf("wanted one short pull per matching minute, got %+v", s)
			}
			if len(sink.photos) != 1 || bytes.Equal((<-sink.photos).JPEG, initial.Frame.JPEG) {
				t.Fatal("missing private image")
			}
		}
		nextMinute()
		if c.Stats().Wakes != 2 {
			t.Fatal("woke outside schedule")
		}
		for _, r := range []*sim.Recorder{sink.Recorder, monitor} {
			for _, u := range r.History("a") {
				if u.State != rc.Sleeping || u.Motion || u.Fault != "" || u.Frame.Video != nil || !bytes.Equal(u.Frame.JPEG, initial.Frame.JPEG) {
					t.Fatal("scheduled picture or state leaked to recorder")
				}
			}
		}
	})
}

func TestRefreshSkipsLiveOfflineAndDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("a", sim.CameraConfig{})
		cfg, sink := scheduleConfig(c, "* * * * *")
		p := open(t, cfg)
		defer p.Close()
		must(t, c.Offline(true))
		check(t, p, "a", rc.Unavailable, false)
		nextMinute()
		must(t, c.Offline(false))
		check(t, p, "a", rc.Sleeping, false)
		if c.Stats().Wakes != 0 {
			t.Fatal("caught up missed schedule")
		}
		time.Sleep(59 * sec)
		must(t, p.Wake("a", 3*sec))
		check(t, p, "a", rc.Live, false)
		nextMinute()
		check(t, p, "a", rc.Live, false)
		time.Sleep(4 * sec)
		check(t, p, "a", rc.Sleeping, false)
		c.Stall(true)
		nextMinute()
		time.Sleep(25 * sec)
		check(t, p, "a", rc.Sleeping, false)
		if s := c.Stats(); s.Wakes != 2 || s.Stops != 2 || len(sink.photos) != 0 {
			t.Fatalf("unexpected retry or takeover: %+v", s)
		}
	})
}

func TestRealDemandPreemptsRefresh(t *testing.T) {
	for _, other := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a := sim.NewCamera("a", sim.CameraConfig{Latency: 4 * sec})
			cfg, sink := scheduleConfig(a, "* * * * *")
			source := cfg.Cameras["a"]
			source.Group = "hub"
			cfg.Cameras["a"] = source
			id, c := "a", a
			if other {
				id, c = "b", sim.NewCamera("b", sim.CameraConfig{})
				cfg.Cameras[id] = rc.Camera{Adapter: c, Group: "hub"}
			}
			p := open(t, cfg)
			defer p.Close()
			nextMinute()
			if !a.Stats().Active {
				t.Fatal("expected background pull")
			}
			must(t, c.Motion(true))
			synctest.Wait()
			time.Sleep(5 * sec)
			check(t, p, id, rc.Live, true)
			if s := a.Stats(); s.Stops != 1 || len(sink.photos) != 0 {
				t.Fatalf("private pull did not yield: %+v", s)
			}
		})
	}
}

func TestRefreshSerializesSharedHub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := sim.NewCamera("a", sim.CameraConfig{Latency: 2 * sec}), sim.NewCamera("b", sim.CameraConfig{Latency: 2 * sec})
		cfg, sink := scheduleConfig(a, "* * * * *")
		for id, c := range map[string]*sim.Camera{"a": a, "b": b} {
			cfg.Cameras[id] = rc.Camera{Adapter: c, Group: "hub", SnapshotSchedule: []string{"* * * * *"}}
		}
		cfg.Recorders["cards"] = rc.Recorder{Adapter: sink, Cameras: []string{"a", "b"}}
		p := open(t, cfg)
		defer p.Close()
		nextMinute()
		if !a.Stats().Active || b.Stats().Active {
			t.Fatal("simultaneous hub wakes")
		}
		time.Sleep(6 * sec)
		synctest.Wait()
		if len(sink.photos) != 2 || b.Stats().Stops != 1 || a.Stats().Stops != 1 {
			t.Fatal("expected sequential captures")
		}
	})
}

func TestSnapshotScheduleValidation(t *testing.T) {
	camera := sim.NewCamera("a", sim.CameraConfig{})
	cfg, _ := scheduleConfig(camera)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"", "@hourly", "60 * * * *", "*/0 * * * *", "* * * * * *", "TZ=UTC", "bad"} {
		cfg, _ := scheduleConfig(camera, "0 8 * * MON-FRI", rule)
		if !errors.Is(cfg.Validate(), rc.ErrInvalid) {
			t.Errorf("accepted %q", rule)
		}
	}
	cfg, _ = scheduleConfig(camera, "0 8 * * MON-FRI")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Recorders["cards"] = rc.Recorder{Cameras: []string{"a"}, Adapter: sim.NewRecorder(1)}
	if !errors.Is(cfg.Validate(), rc.ErrInvalid) {
		t.Fatal("would wake a camera for no renderer")
	}
	cfg, _ = scheduleConfig(sim.NewCamera("a", sim.CameraConfig{SelfWakeOnly: true}), "* * * * *")
	if !errors.Is(cfg.Validate(), rc.ErrInvalid) {
		t.Fatal("would wake a passive camera")
	}
}

// A still-capable adapter can take a new picture without touching Stream.
type stillCamera struct {
	*sim.Camera
	stills int
}

func (c *stillCamera) CaptureSnapshot(ctx context.Context, _ rc.StreamSamples) (rc.Frame, error) {
	c.stills++
	switch c.stills {
	case 1:
		return rc.Frame{JPEG: picture.Live("a", 8)}, nil
	case 2:
		return rc.Frame{}, rc.ErrUnavailable
	default:
		return rc.Frame{JPEG: []byte("broken image")}, nil
	}
}

func TestAdapterOwnsSnapshotCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &stillCamera{Camera: sim.NewCamera("a", sim.CameraConfig{})}
		cfg, sink := scheduleConfig(c, "* * * * *")
		p := open(t, cfg)
		defer p.Close()
		nextMinute()
		if len(sink.photos) != 1 || !bytes.Equal((<-sink.photos).JPEG, picture.Live("a", 8)) {
			t.Fatal("missing fresh native picture")
		}
		nextMinute()
		nextMinute()
		if u := check(t, p, "a", rc.Sleeping, false); u.Measured.Width != 0 || u.Measured.Height != 0 {
			t.Fatal("a native still must not set video resolution")
		}
		if c.stills != 3 || c.Stats().Starts != 0 || len(sink.photos) != 0 {
			t.Fatal("scheduler opened video, retried, or forwarded a failed capture")
		}
		check(t, p, "a", rc.Sleeping, false)
	})
	// A camera with only the base interface never implicitly opts in.
	base := struct{ rc.CameraAdapter }{sim.NewCamera("a", sim.CameraConfig{})}
	cfg, _ := scheduleConfig(base, "* * * * *")
	if !errors.Is(cfg.Validate(), rc.ErrInvalid) {
		t.Fatal("accepted a schedule without a snapshot operation")
	}
}

func TestSnapshotFromStreamStopsAtFirstIndependentPicture(t *testing.T) {
	camera := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame, 4)}
	camera.input <- packet(rc.CodecH264, avcP)
	camera.input <- packet(rc.CodecH264, avcIDR)
	key := packet(rc.CodecH264, avcHeader+avcIDR)
	camera.input <- key
	close(camera.input)
	frame, err := rc.SnapshotFromStream(t.Context(), camera, rc.StreamSamples{})
	if err != nil || frame.Video == nil || !frame.Video.Keyframe || !bytes.Equal(frame.Video.Data, key.Video.Data) {
		t.Fatalf("missing independent picture: %v", err)
	}
}

func TestSizeOnlyPrivatePullStopsAtFirstKeyframe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame, 1)}
		cfg, _ := scheduleConfig(c, "* * * * *")
		p := open(t, cfg)
		defer p.Close()
		f := packet(rc.CodecH265, hevcHeader+hevcIDR)
		f.JPEG = picture.Live("preview", 1)
		c.input <- f
		nextMinute()
		if u := check(t, p, "a", rc.Sleeping, false); u.Measured.Width != 64 || u.Measured.Height != 64 || u.Measured.FPS != 0 {
			t.Fatalf("private capture did not select the video size immediately: %dx%d at %d", u.Measured.Width, u.Measured.Height, u.Measured.FPS)
		}
	})
}
