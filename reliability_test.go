package rosettacam_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

type recorderFunc func(context.Context, rc.RecorderPort) error

func (f recorderFunc) Run(ctx context.Context, port rc.RecorderPort) error { return f(ctx, port) }

func TestRecorderFailureRevokesItsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := sim.NewCamera("a", sim.CameraConfig{})
		fail := make(chan struct{})
		broken := errors.New("recorder failed")
		rec := recorderFunc(func(ctx context.Context, port rc.RecorderPort) error {
			if err := port.Request(rc.Demand{Camera: "a", Session: "viewer", Action: rc.Start, TTL: sec}); err != nil {
				return err
			}
			select {
			case <-fail:
				return broken
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: a}},
			Recorders: map[string]rc.Recorder{"client": {Adapter: rec, Cameras: []string{"a"}, AllowDemand: true}}})
		defer p.Close()
		check(t, p, "a", rc.Live, false)
		close(fail)
		check(t, p, "a", rc.Sleeping, false)
		// The application can still request a snapshot via a manual wake.
		must(t, p.Wake("a", sec))
		check(t, p, "a", rc.Live, false)
		must(t, p.Release("a"))
		check(t, p, "a", rc.Sleeping, false)
		if err := p.Close(); !errors.Is(err, broken) {
			t.Fatal(err)
		}
	})
}

func TestQueueOverflowIsLocal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("a", sim.CameraConfig{SelfWakeOnly: true})
		probe := sim.NewRecorder(4)
		unpause := make(chan struct{})
		slow := recorderFunc(func(ctx context.Context, port rc.RecorderPort) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-unpause:
				_, err := port.Next(ctx)
				return err
			}
		})
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}}, Recorders: map[string]rc.Recorder{
			"slow":    {Adapter: slow, Cameras: []string{"a"}},
			"healthy": {Adapter: probe, Cameras: []string{"a"}},
		}})
		defer p.Close()
		for i := range 30 {
			must(t, c.Motion(i%2 == 0))
			synctest.Wait()
		}
		close(unpause)
		synctest.Wait()
		if probe.Frames("a") != 31 {
			t.Fatalf("other reader only got %d updates", probe.Frames("a"))
		}
		must(t, c.Available(true))
		check(t, p, "a", rc.Live, false)
		if u, ok := probe.Latest("a"); !ok || u.State != rc.Live {
			t.Fatal("other reader lost automatic video after overflow")
		}
		if err := p.Close(); !errors.Is(err, rc.ErrOverflow) {
			t.Fatal(err)
		}
	})
}

type scriptedSource struct {
	*sim.Camera
	events chan rc.Event
	starts int
	denied bool
}

func (c *scriptedSource) Watch(ctx context.Context, emit func(rc.Event)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-c.events:
			emit(e)
		}
	}
}

func (c *scriptedSource) Stream(ctx context.Context, mode rc.OpenMode, emit func(rc.Frame)) error {
	c.starts++
	if c.denied {
		return fmt.Errorf("sensitive vendor text: %w", rc.ErrDenied)
	}
	emit(rc.Frame{JPEG: []byte("corrupt")})
	<-ctx.Done()
	return ctx.Err()
}

func TestStaleEventsAndInvalidFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &scriptedSource{Camera: sim.NewCamera("a", sim.CameraConfig{}), events: make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}}, Policy: rc.Policy{FirstFrameTimeout: sec}})
		defer p.Close()
		c.events <- rc.Event{ID: "clear", Kind: rc.Motion}
		c.events <- rc.Event{ID: "late", Kind: rc.Motion, Active: true, At: time.Now().Add(-sec)}
		c.events <- rc.Event{ID: "clear", Kind: rc.Motion, Active: true}
		c.events <- rc.Event{ID: "future", Kind: rc.Motion, Active: true, At: time.Now().Add(time.Hour)}
		check(t, p, "a", rc.Sleeping, false)
		if c.starts != 0 {
			t.Fatal("stale wake")
		}
		c.events <- rc.Event{ID: "real", Kind: rc.Motion, Active: true}
		check(t, p, "a", rc.Waking, true)
		time.Sleep(sec)
		check(t, p, "a", rc.Unavailable, true)
	})
}

func TestDuplicateMotionDoesNotRenewHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &scriptedSource{Camera: sim.NewCamera("a", sim.CameraConfig{}), events: make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}},
			Policy: rc.Policy{MotionHold: 2 * sec}})
		defer p.Close()
		pulse := rc.Event{ID: "same", Kind: rc.Motion, Active: true}
		c.events <- pulse
		check(t, p, "a", rc.Waking, true)
		time.Sleep(sec)
		c.events <- pulse
		time.Sleep(sec)
		check(t, p, "a", rc.Sleeping, true)
	})
}

func TestPermanentFailureBlocksRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &scriptedSource{Camera: sim.NewCamera("a", sim.CameraConfig{}), events: make(chan rc.Event), denied: true}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}}})
		defer p.Close()
		must(t, p.Wake("a", 6*sec))
		time.Sleep(4 * sec)
		if u := check(t, p, "a", rc.Unavailable, false); u.Fault != "stream_denied" || c.starts != 1 {
			t.Fatalf("fault=%q starts=%d", u.Fault, c.starts)
		}
		if err := p.Wake("a", sec); !errors.Is(err, rc.ErrUnavailable) {
			t.Fatal(err)
		}
	})
}

func TestRecorderReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("a", sim.CameraConfig{})
		n := sim.NewRecorder(4)
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}},
			Recorders: map[string]rc.Recorder{"n": {Adapter: n, Cameras: []string{"a"}, AllowDemand: true}}})
		defer p.Close()
		d := rc.Demand{Camera: "a", Session: "first", Action: rc.Start, TTL: sec}
		must(t, n.Request(d))
		check(t, p, "a", rc.Live, false)
		time.Sleep(sec / 2)
		must(t, n.Request(d))
		time.Sleep(sec / 2)
		check(t, p, "a", rc.Sleeping, false)
		if err := n.Request(d); !errors.Is(err, rc.ErrExpired) {
			t.Fatal(err)
		}
		d.Session = "second"
		d.Action = rc.End
		must(t, n.Request(d))
		d.Action = rc.Start
		if err := n.Request(d); !errors.Is(err, rc.ErrExpired) {
			t.Fatal(err)
		}
		check(t, p, "a", rc.Sleeping, false)
	})
}

func TestSimultaneousCloseAndWake(t *testing.T) {
	for range 12 {
		c := sim.NewCamera("a", sim.CameraConfig{Latency: sec})
		p, err := rc.Open(t.Context(), rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}}})
		must(t, err)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() { _ = p.Wake("a", sec) })
			wg.Go(func() { _ = p.Close() })
		}
		wg.Wait()
		if c.Stats().Active {
			t.Fatal("pull survived Close")
		}
	}
}
