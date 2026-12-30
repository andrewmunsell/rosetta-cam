package rosettacam_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// Use the simulator's real wake and stream behavior with scripted viewer
// observations. A zero event disconnects the watcher.
type viewSource struct {
	rc.CameraAdapter
	events chan rc.Event
}

func (c viewSource) Watch(ctx context.Context, emit func(rc.Event)) error {
	emit(rc.Event{Kind: rc.Offline})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-c.events:
			if e.Kind == 0 {
				return rc.ErrUnavailable
			}
			emit(e)
		}
	}
}

func (c viewSource) view(active bool) {
	c.events <- rc.Event{Kind: rc.ExternalView, Active: active}
}

func TestExternalViewIndependentDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam := sim.NewCamera("a", sim.CameraConfig{})
		c := viewSource{cam, make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}},
			Policy: rc.Policy{MotionHold: sec, AlarmTimeout: sec}})
		defer p.Close()
		c.view(true)
		check(t, p, "a", rc.Live, false)
		c.events <- rc.Event{Kind: rc.Motion, Active: true}
		check(t, p, "a", rc.Live, true)
		time.Sleep(2 * sec)
		check(t, p, "a", rc.Live, false)
		c.events <- rc.Event{Kind: rc.Motion, Active: true}
		c.view(false)
		check(t, p, "a", rc.Live, true)
		time.Sleep(sec)
		check(t, p, "a", rc.Sleeping, false)
		must(t, p.Wake("a", 5*sec))
		c.view(true)
		c.view(false)
		check(t, p, "a", rc.Live, false)
		must(t, p.Release("a"))
		check(t, p, "a", rc.Sleeping, false)
		if s := cam.Stats(); s.Wakes != 2 || s.Attaches != 0 || s.Stops != 2 {
			t.Fatalf("unexpected camera pulls: %+v", s)
		}
	})
}

func TestExternalViewBudgetAndLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam := sim.NewCamera("a", sim.CameraConfig{})
		c := viewSource{cam, make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}},
			Policy: rc.Policy{MaxLive: 2 * sec, Cooldown: sec, RetryDelay: sec}})
		defer p.Close()
		c.view(true)
		check(t, p, "a", rc.Live, false)
		time.Sleep(2 * sec)
		check(t, p, "a", rc.Sleeping, false)
		c.view(true)
		time.Sleep(sec)
		c.view(true)
		check(t, p, "a", rc.Sleeping, false)
		c.view(false)
		c.view(true)
		check(t, p, "a", rc.Live, false)
		c.events <- rc.Event{Kind: rc.Offline, Active: true}
		check(t, p, "a", rc.Unavailable, false)
		c.events <- rc.Event{Kind: rc.Offline}
		check(t, p, "a", rc.Sleeping, false)
		c.view(true)
		check(t, p, "a", rc.Live, false)
		c.events <- rc.Event{} // watcher failed
		check(t, p, "a", rc.Unavailable, false)
		time.Sleep(sec)
		check(t, p, "a", rc.Sleeping, false)
		if s := cam.Stats(); s.Wakes != 3 || s.Stops != 3 {
			t.Fatalf("unexpected camera pulls: %+v", s)
		}
	})
}

func TestExternalViewNormalCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam := &packetSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Frame)}
		c := viewSource{cam, make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"a": {Adapter: c}}})
		defer p.Close()
		c.view(true)
		cam.input <- packet(rc.CodecH264, avcHeader+avcIDR)
		check(t, p, "a", rc.Live, false)
		close(cam.input)
		check(t, p, "a", rc.Sleeping, false)
		cam.input = make(chan rc.Frame)
		c.view(true)
		time.Sleep(2 * sec)
		check(t, p, "a", rc.Sleeping, false)
		c.view(false)
		c.view(true)
		check(t, p, "a", rc.Waking, false)
	})
}

func TestExternalViewYieldsToMotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := viewSource{sim.NewCamera("a", sim.CameraConfig{}), make(chan rc.Event)}
		b := sim.NewCamera("b", sim.CameraConfig{})
		gate := viewSource{sim.NewCamera("gate", sim.CameraConfig{SelfWakeOnly: true}), make(chan rc.Event)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{
			"a": {Adapter: a, Group: "base"}, "b": {Adapter: b, Group: "base"}, "gate": {Adapter: gate},
		}, Policy: rc.Policy{MotionHold: sec}})
		defer p.Close()
		gate.view(true)
		check(t, p, "gate", rc.Sleeping, false)
		a.view(true)
		check(t, p, "a", rc.Live, false)
		must(t, b.Motion(true))
		check(t, p, "b", rc.Live, true)
		check(t, p, "a", rc.Waking, false)
		a.view(false)
		time.Sleep(2 * sec)
		check(t, p, "a", rc.Sleeping, false)
	})
}
