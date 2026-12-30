package rosettacam_test

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

const sec = time.Second

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, cfg rc.Config) *rc.Proxy {
	t.Helper()
	p, err := rc.Open(context.Background(), cfg)
	must(t, err)
	synctest.Wait()
	return p
}

func check(t *testing.T, p *rc.Proxy, id string, state rc.State, motion bool) rc.Update {
	t.Helper()
	synctest.Wait()
	u, err := p.Snapshot(id)
	must(t, err)
	if u.State != state || u.Motion != motion {
		t.Fatalf("%s got state=%s fault=%s motion=%v, want %s motion=%v", id, u.State, u.Fault, u.Motion, state, motion)
	}
	return u
}

func TestContinuousMotionAndPrivacy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("yard", sim.CameraConfig{Latency: sec})
		n := sim.NewRecorder(128)
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}},
			Recorders: map[string]rc.Recorder{"nvr": {Adapter: n, Cameras: []string{"yard"}}},
			Policy:    rc.Policy{MotionHold: 3 * sec, AlarmTimeout: 2 * sec}})
		defer p.Close()
		idle := check(t, p, "yard", rc.Sleeping, false)
		time.Sleep(2 * sec)
		synctest.Wait()
		if n.Frames("yard") < 20 {
			t.Fatal("sleeping stream stopped")
		}
		still, err := n.Snapshot("yard")
		must(t, err)
		still.Frame.JPEG[0] = 0
		if err := n.Request(rc.Demand{Camera: "yard", Session: "viewer", Action: rc.Start, TTL: sec}); !errors.Is(err, rc.ErrDenied) {
			t.Fatal(err)
		}
		if c.Stats().Starts != 0 {
			t.Fatal("passive read woke camera")
		}
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Waking, true)
		time.Sleep(sec)
		live := check(t, p, "yard", rc.Live, true)
		if bytes.Equal(live.Frame.JPEG, idle.Frame.JPEG) {
			t.Fatal("sleeping slate during live video")
		}
		must(t, c.Motion(false))
		check(t, p, "yard", rc.Live, false)
		time.Sleep(2 * sec)
		after := check(t, p, "yard", rc.Sleeping, false)
		if !bytes.Equal(idle.Frame.JPEG, after.Frame.JPEG) {
			t.Fatal("stale or mutated sleeping frame")
		}
		if s := c.Stats(); s.Starts != 1 || s.Stops != 1 || s.Active {
			t.Fatalf("unbalanced pulls %+v", s)
		}
		var prev uint64
		var alarm bool
		for _, u := range n.History("yard") {
			if prev != 0 && u.Sequence != prev+1 {
				t.Fatalf("sequence discontinuity %d -> %d", prev, u.Sequence)
			}
			prev = u.Sequence
			if u.Motion {
				alarm = true
			}
			if _, err := jpeg.Decode(bytes.NewReader(u.Frame.JPEG)); err != nil {
				t.Fatal(err)
			}
		}
		if !alarm || prev != after.Sequence {
			t.Fatal("recorder missed transition")
		}
	})
}

func TestIndependentViewerLeases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("yard", sim.CameraConfig{})
		a, b := sim.NewRecorder(4), sim.NewRecorder(4)
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}, "other": {Adapter: sim.NewCamera("other", sim.CameraConfig{})}},
			Recorders: map[string]rc.Recorder{
				"a": {Adapter: a, Cameras: []string{"yard"}, AllowDemand: true},
				"b": {Adapter: b, Cameras: []string{"yard"}, AllowDemand: true},
			}})
		defer p.Close()
		d := rc.Demand{Camera: "other", Session: "same", Action: rc.Start, TTL: 2 * sec}
		if err := a.Request(d); !errors.Is(err, rc.ErrDenied) {
			t.Fatalf("unmapped demand %v", err)
		}
		if _, err := a.Snapshot("other"); !errors.Is(err, rc.ErrDenied) {
			t.Fatalf("unmapped snapshot %v", err)
		}
		if _, ok := a.Latest("other"); ok {
			t.Fatal("cross-camera leak")
		}
		d.Camera = "yard"
		must(t, a.Request(d))
		must(t, b.Request(d))
		check(t, p, "yard", rc.Live, false)
		time.Sleep(sec)
		d.Action = rc.End
		must(t, a.Request(d))
		must(t, a.Request(d))
		d.Action = rc.Renew
		must(t, b.Request(d))
		time.Sleep(1500 * time.Millisecond)
		check(t, p, "yard", rc.Live, false)
		if c.Stats().Starts != 1 {
			t.Fatal("shared viewers opened multiple streams")
		}
		time.Sleep(sec)
		check(t, p, "yard", rc.Sleeping, false)
		if err := b.Request(d); !errors.Is(err, rc.ErrExpired) {
			t.Fatalf("renew after expiry %v", err)
		}
	})
}

func TestSelfWakeRequiresAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("gate", sim.CameraConfig{SelfWakeOnly: true})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"gate": {Adapter: c}}})
		defer p.Close()
		if err := p.Wake("gate", sec); !errors.Is(err, rc.ErrUnsupported) {
			t.Fatal(err)
		}
		must(t, c.Motion(true))
		check(t, p, "gate", rc.Sleeping, true)
		must(t, c.Available(true))
		check(t, p, "gate", rc.Live, true)
		must(t, c.Available(false))
		check(t, p, "gate", rc.Sleeping, true)
		if s := c.Stats(); s.Attaches != 1 || s.Wakes != 0 || s.Active {
			t.Fatalf("%+v", s)
		}
	})
}

func TestMotionHoldRestartsOnEachDetection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("yard", sim.CameraConfig{Latency: sec})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}},
			Policy: rc.Policy{MotionHold: 3 * sec, MaxLive: 6 * sec}})
		defer p.Close()
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Waking, true)
		time.Sleep(2 * sec)
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Live, true)
		time.Sleep(2 * sec) // past the first deadline
		check(t, p, "yard", rc.Live, true)
		time.Sleep(sec) // three seconds after the second pulse
		check(t, p, "yard", rc.Sleeping, true)
		if s := c.Stats(); s.Starts != 1 || s.Stops != 1 {
			t.Fatalf("renewal restarted the pull: %+v", s)
		}

		for range 3 {
			must(t, c.Motion(true))
			synctest.Wait()
			time.Sleep(2 * sec)
		}
		check(t, p, "yard", rc.Sleeping, true) // maxLive won
		if s := c.Stats(); s.Starts != 2 || s.Stops != 2 {
			t.Fatalf("motion bypassed the hard limit: %+v", s)
		}
	})
}

// This adapter can attribute its passive stream to a detection. An ordinary
// Available event makes no such claim, even if it coincides with motion.
type motionAttachment struct{ *sim.Camera }

func (c motionAttachment) Watch(ctx context.Context, emit func(rc.Event)) error {
	return c.Camera.Watch(ctx, func(e rc.Event) {
		e.MotionTriggered = e.Kind == rc.Available && e.Active
		emit(e)
	})
}

func TestMotionHoldOnlyLimitsMotionAttachments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := sim.NewCamera("a", sim.CameraConfig{SelfWakeOnly: true})
		b := sim.NewCamera("b", sim.CameraConfig{SelfWakeOnly: true})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{
			"a": {Adapter: a}, "b": {Adapter: motionAttachment{b}},
		}, Policy: rc.Policy{MotionHold: sec}})
		defer p.Close()
		must(t, a.Available(true))
		must(t, b.Available(true))
		check(t, p, "a", rc.Live, false)
		check(t, p, "b", rc.Sleeping, false)
		time.Sleep(2 * sec)
		check(t, p, "a", rc.Live, false)
		must(t, a.Motion(true))
		must(t, b.Motion(true))
		check(t, p, "b", rc.Live, true)
		time.Sleep(sec)
		check(t, p, "a", rc.Live, true)
		check(t, p, "b", rc.Sleeping, true)
		must(t, b.Motion(true))
		check(t, p, "b", rc.Live, true)
		must(t, a.Available(false))
		must(t, b.Available(false))
		check(t, p, "a", rc.Sleeping, true)
		check(t, p, "b", rc.Sleeping, true)
		if a.Stats().Attaches != 1 || b.Stats().Attaches != 2 {
			t.Fatalf("unexpected attachments: %+v, %+v", a.Stats(), b.Stats())
		}
	})
}

func TestWithdrawnStreamDoesNotWakeAgainForOldMotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("yard", sim.CameraConfig{})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}}})
		defer p.Close()
		must(t, c.Available(true))
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Live, true)
		must(t, c.Available(false))
		time.Sleep(2 * sec)
		check(t, p, "yard", rc.Sleeping, true)
		if s := c.Stats(); s.Attaches != 1 || s.Wakes != 0 {
			t.Fatalf("woke after withdrawal: %+v", s)
		}
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Live, true)
	})
}

func TestMotionExpiryPreservesViewer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("yard", sim.CameraConfig{})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"yard": {Adapter: c}},
			Policy: rc.Policy{MotionHold: sec}})
		defer p.Close()
		must(t, c.Motion(true))
		check(t, p, "yard", rc.Live, true)
		must(t, p.Wake("yard", 3*sec))
		time.Sleep(2 * sec)
		check(t, p, "yard", rc.Live, true)
		must(t, p.Release("yard"))
		check(t, p, "yard", rc.Sleeping, true)
		if s := c.Stats(); s.Starts != 1 || s.Stops != 1 {
			t.Fatalf("viewer lost shared stream: %+v", s)
		}
	})
}

func TestHubPreemptionAndBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := sim.NewCamera("a", sim.CameraConfig{}), sim.NewCamera("b", sim.CameraConfig{})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: a, Group: "shared"}, "b": {Adapter: b, Group: "shared"}},
			Policy: rc.Policy{MaxLive: 4 * sec, MotionHold: sec, Cooldown: sec}})
		defer p.Close()
		must(t, p.Wake("a", 4*sec))
		check(t, p, "a", rc.Live, false)
		must(t, b.Motion(true))
		check(t, p, "b", rc.Live, true)
		if a.Stats().Active {
			t.Fatal("two streams on one hub")
		}
		time.Sleep(1500 * time.Millisecond)
		check(t, p, "a", rc.Live, false)
		check(t, p, "b", rc.Sleeping, true)
		must(t, p.Wake("a", 4*sec))
		time.Sleep(2500 * time.Millisecond)
		check(t, p, "a", rc.Sleeping, false)
		if err := p.Wake("a", sec); !errors.Is(err, rc.ErrBusy) {
			t.Fatalf("cooldown bypassed: %v", err)
		}
		time.Sleep(sec)
		must(t, p.Wake("a", sec))
		check(t, p, "a", rc.Live, false)
		must(t, p.Release("a"))
		check(t, p, "a", rc.Sleeping, false)
	})
}

func TestFaultsKeepAlarmAndBoundRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("a", sim.CameraConfig{})
		c.Stall(true)
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}},
			Policy: rc.Policy{FirstFrameTimeout: sec, StallTimeout: sec, RetryDelay: sec, MotionHold: 8 * sec, AlarmTimeout: 9 * sec}})
		defer p.Close()
		must(t, c.Motion(true))
		check(t, p, "a", rc.Waking, true)
		time.Sleep(sec)
		if u := check(t, p, "a", rc.Unavailable, true); u.Fault != "first_frame_timeout" {
			t.Fatal(u.Fault)
		}
		c.Stall(false)
		time.Sleep(sec)
		check(t, p, "a", rc.Live, true)
		c.Stall(true)
		time.Sleep(1100 * time.Millisecond)
		if u := check(t, p, "a", rc.Unavailable, true); u.Fault != "stalled" {
			t.Fatal(u.Fault)
		}
		c.Stall(false)
		time.Sleep(sec)
		check(t, p, "a", rc.Live, true)
		c.Drop()
		check(t, p, "a", rc.Unavailable, true)
		time.Sleep(sec)
		check(t, p, "a", rc.Live, true)
		must(t, c.Offline(true))
		check(t, p, "a", rc.Unavailable, true)
		starts := c.Stats().Starts
		time.Sleep(4 * sec)
		check(t, p, "a", rc.Unavailable, false)
		must(t, c.Offline(false))
		check(t, p, "a", rc.Sleeping, false)
		if c.Stats().Starts != starts {
			t.Fatal("unexpected offline or stale retry")
		}
	})
}

func TestValidateAndClose(t *testing.T) {
	c := sim.NewCamera("a", sim.CameraConfig{})
	cameras := map[string]rc.Camera{"a": {Adapter: c}}
	for _, cfg := range []rc.Config{
		{}, {Cameras: map[string]rc.Camera{"bad": {}}},
		{Cameras: cameras, Policy: rc.Policy{Interval: -1}},
		{Cameras: cameras, Recorders: map[string]rc.Recorder{"r": {Adapter: sim.NewRecorder(1), Cameras: []string{"a", "a"}}}},
	} {
		if err := cfg.Validate(); !errors.Is(err, rc.ErrInvalid) {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cam := sim.NewCamera("a", sim.CameraConfig{})
		p, err := rc.Open(ctx, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: cam}}})
		must(t, err)
		must(t, p.Wake("a", sec))
		check(t, p, "a", rc.Live, false)
		cancel()
		must(t, p.Close())
		must(t, p.Close())
		if cam.Stats().Active {
			t.Fatal("stream not shut down")
		}
		if _, err := p.Snapshot("a"); !errors.Is(err, rc.ErrClosed) {
			t.Fatal(err)
		}
	})
}
