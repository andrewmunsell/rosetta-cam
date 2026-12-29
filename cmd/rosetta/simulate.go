package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/capture"
	"rosettacam/testkit/sim"
)

func simulate(ctx context.Context, out io.Writer, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	yard := sim.NewCamera("yard", sim.CameraConfig{Latency: 450 * time.Millisecond})
	gate := sim.NewCamera("gate", sim.CameraConfig{SelfWakeOnly: true, Latency: 450 * time.Millisecond})
	passive, viewer := sim.NewRecorder(1), sim.NewRecorder(1)
	cameras := []string{"yard", "gate"}
	cfg := rc.Config{
		Cameras: map[string]rc.Camera{"yard": {Adapter: yard}, "gate": {Adapter: gate}},
		Recorders: map[string]rc.Recorder{
			"passive": {Adapter: passive, Cameras: cameras},
			"viewer":  {Adapter: viewer, Cameras: cameras, AllowDemand: true},
		},
		Policy: rc.Policy{MotionHold: 2 * time.Second},
	}
	if dir != "" {
		if err := addCapture(cfg, "capture", dir, cameras); err != nil {
			return err
		}
	}

	log := timeline{start: time.Now(), out: out, updates: passive.Observations(), last: make(map[string]rc.Update)}
	proxy, err := rc.Open(ctx, cfg)
	if err != nil {
		return err
	}
	err = log.scenario(ctx, yard, gate, passive, viewer)
	if err := errors.Join(err, proxy.Close()); err != nil {
		return err
	}
	y, g := yard.Stats(), gate.Stats()
	if y.Wakes != 3 || y.Attaches != 0 || g.Wakes != 0 || g.Attaches != 1 || y.Stops != y.Starts || g.Stops != g.Starts {
		return fmt.Errorf("unexpected stream counters: yard %+v, gate %+v", y, g)
	}
	fmt.Fprintf(out, "PASS  yard %d remote wakes, gate %d passive attachment and %d remote wakes\n", y.Wakes, g.Attaches, g.Wakes)
	if dir != "" {
		fmt.Fprintln(out, "Recordings saved in", dir)
	}
	return nil
}

type timeline struct {
	start   time.Time
	out     io.Writer
	updates <-chan rc.Update
	last    map[string]rc.Update
}

// wait follows the passive recorder, counting matching frames instead of
// sleeping for an assumed response time. Print only state and alarm changes.
func (l *timeline) wait(ctx context.Context, camera string, state rc.State, motion bool, count int) error {
	timeout := time.NewTimer(6 * time.Second)
	defer timeout.Stop()
	for count > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			u := l.last[camera]
			return fmt.Errorf("timeout waiting for %s %s motion=%t, last %s motion=%t %s", camera, state, motion, u.State, u.Motion, u.Fault)
		case u := <-l.updates:
			prev := l.last[u.Camera]
			if u.Sequence <= prev.Sequence || len(u.Frame.JPEG) == 0 {
				return fmt.Errorf("invalid frame for %s at sequence %d", u.Camera, u.Sequence)
			}
			l.last[u.Camera] = u
			if u.State != prev.State || u.Motion != prev.Motion {
				fmt.Fprintf(l.out, "%5.2fs  %-4s  %-11s motion=%t\n", u.At.Sub(l.start).Seconds(), u.Camera, u.State, u.Motion)
			}
			if u.Camera == camera && u.State == state && u.Motion == motion {
				count--
			}
		}
	}
	return nil
}

func (l *timeline) scenario(ctx context.Context, yard, gate *sim.Camera, passive, viewer *sim.Recorder) error {
	select {
	case <-viewer.Ready():
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(6 * time.Second):
		return errors.New("viewer did not connect")
	}
	for _, id := range []string{"yard", "gate"} {
		if err := l.wait(ctx, id, rc.Sleeping, false, 3); err != nil {
			return err
		}
		s, err := passive.Snapshot(id)
		if err != nil {
			return err
		}
		if s.State != rc.Sleeping || len(s.Frame.JPEG) == 0 {
			return fmt.Errorf("invalid sleeping snapshot for %s", id)
		}
	}
	request := rc.Demand{Camera: "yard", Session: "demo", Action: rc.Start, TTL: 30 * time.Second}
	if err := passive.Request(request); !errors.Is(err, rc.ErrDenied) {
		return fmt.Errorf("passive viewer should be denied, got %v", err)
	}
	gateRequest := request
	gateRequest.Camera = "gate"
	if err := viewer.Request(gateRequest); !errors.Is(err, rc.ErrUnsupported) {
		return fmt.Errorf("gate should reject remote wake, got %v", err)
	}
	if yard.Stats().Starts != 0 || gate.Stats().Starts != 0 {
		return errors.New("unexpected stream before motion")
	}
	fmt.Fprintln(l.out, "Passive snapshots kept both cameras asleep. Gate rejects remote wake.")

	// Each action is followed by an observation from the passive recorder.
	startView := func() error {
		fmt.Fprintln(l.out, "Simulated viewer opens yard. Testing interruption and recovery.")
		return viewer.Request(request)
	}
	selfWake := func() error {
		fmt.Fprintln(l.out, "Gate wakes itself. Rosetta Cam attaches without a wake command.")
		return gate.Available(true)
	}
	end := request
	end.Action = rc.End
	steps := []struct {
		action func() error
		camera string
		state  rc.State
		motion bool
		frames int
	}{
		{func() error { return yard.Motion(true) }, "yard", rc.Waking, true, 1},
		{nil, "yard", rc.Live, true, 3},
		{func() error { return yard.Motion(false) }, "yard", rc.Sleeping, false, 1},
		{startView, "yard", rc.Waking, false, 1},
		{nil, "yard", rc.Live, false, 6},
		{func() error { return yard.Offline(true) }, "yard", rc.Unavailable, false, 5},
		{func() error { return yard.Offline(false) }, "yard", rc.Live, false, 6},
		{func() error { return viewer.Request(end) }, "yard", rc.Sleeping, false, 1},
		{selfWake, "gate", rc.Waking, false, 1},
		{nil, "gate", rc.Live, false, 8},
		{func() error { return gate.Available(false) }, "gate", rc.Sleeping, false, 3},
	}
	for _, step := range steps {
		if step.action != nil {
			if err := step.action(); err != nil {
				return fmt.Errorf("%s: %w", step.camera, err)
			}
		}
		if err := l.wait(ctx, step.camera, step.state, step.motion, step.frames); err != nil {
			return err
		}
	}
	return nil
}

func addCapture(cfg rc.Config, id, dir string, cameras []string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return fmt.Errorf("create new recording directory: %w", err)
	}
	rec, err := capture.New(dir)
	if err != nil {
		return err
	}
	cfg.Recorders[id] = rc.Recorder{Adapter: rec, Cameras: cameras}
	return nil
}
