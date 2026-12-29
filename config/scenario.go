package config

import (
	"context"
	"fmt"
	"slices"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// Simulation schedules events relative to the instant the simulators are ready.
// With zero Duration the proxy keeps running until its context is canceled.
type Simulation struct {
	Duration    time.Duration `yaml:"duration"`
	RepeatEvery time.Duration `yaml:"repeatEvery"`
	Events      []Event       `yaml:"events"`
}

// Event changes a simulated camera or requests video through a recorder.
type Event struct {
	At       time.Duration `yaml:"at"`
	Camera   string        `yaml:"camera"`
	Action   string        `yaml:"action"`
	Active   *bool         `yaml:"active"`
	Recorder string        `yaml:"recorder"`
	Session  string        `yaml:"session"`
	TTL      time.Duration `yaml:"ttl"`
}

type viewID struct{ recorder, camera, session string }
type viewWindow struct{ at, ttl time.Duration }

func (s Simulation) validate(cfg rc.Config) error {
	if s.Duration < 0 {
		return fmt.Errorf("%w: simulation.duration must be nonnegative", rc.ErrInvalid)
	}
	if s.RepeatEvery != 0 && (s.RepeatEvery < time.Millisecond || s.Duration != 0 || len(s.Events) == 0) {
		return fmt.Errorf("%w: simulation.repeatEvery needs a period of at least 1ms, nonempty events and no duration", rc.ErrInvalid)
	}
	views := make(map[viewID]viewWindow)
	var previous time.Duration
	for i, e := range s.Events {
		if s.RepeatEvery > 0 && (e.At >= s.RepeatEvery || e.Recorder != "") {
			return fmt.Errorf("%w: simulation.events[%d] must be a camera event before repeatEvery", rc.ErrInvalid, i)
		}
		if e.At < previous || s.Duration > 0 && e.At >= s.Duration {
			return fmt.Errorf("%w: simulation.events[%d].at must be nonnegative, ordered and before the simulation ends", rc.ErrInvalid, i)
		}
		if err := e.validate(cfg, views); err != nil {
			return fmt.Errorf("%w: simulation.events[%d]: %v", rc.ErrInvalid, i, err)
		}
		previous = e.At
	}
	return nil
}

func (e Event) validate(cfg rc.Config, views map[viewID]viewWindow) error {
	camera, ok := cfg.Cameras[e.Camera].Adapter.(*sim.Camera)
	if !ok {
		return fmt.Errorf("camera %q must name a simulated camera", e.Camera)
	}
	switch e.Action {
	case "motion", "available", "offline", "stall", "drop":
		if e.Action == "drop" && e.Active != nil {
			return fmt.Errorf("drop does not accept active")
		}
		if e.Action != "drop" && e.Active == nil {
			return fmt.Errorf("%s requires active", e.Action)
		}
		if e.Recorder != "" || e.Session != "" || e.TTL != 0 {
			return fmt.Errorf("%s does not accept recorder, session or ttl", e.Action)
		}
		return nil
	case "start", "renew", "end":
		if e.Active != nil {
			return fmt.Errorf("%s does not accept active", e.Action)
		}
	default:
		return fmt.Errorf("unknown action %q", e.Action)
	}

	r := cfg.Recorders[e.Recorder]
	if _, ok := r.Adapter.(*sim.Recorder); !ok {
		return fmt.Errorf("recorder %q must name a simulated recorder", e.Recorder)
	}
	if !r.AllowDemand || !slices.Contains(r.Cameras, e.Camera) {
		return fmt.Errorf("recorder %q needs allowDemand and a mapping to %q", e.Recorder, e.Camera)
	}
	if !camera.Capabilities().RemoteWake {
		return fmt.Errorf("camera %q does not support remote wake", e.Camera)
	}
	if !rc.ValidID(e.Session) {
		return fmt.Errorf("invalid session %q", e.Session)
	}
	maxLive := cfg.Policy.MaxLive
	if maxLive == 0 {
		maxLive = rc.DefaultPolicy().MaxLive
	}
	if e.Action == "end" {
		if e.TTL != 0 {
			return fmt.Errorf("end does not accept ttl")
		}
	} else if e.TTL <= 0 || e.TTL > maxLive {
		return fmt.Errorf("ttl must be positive and at most %s", maxLive)
	}

	key := viewID{e.Recorder, e.Camera, e.Session}
	view, seen := views[key]
	if e.Action == "start" && seen {
		return fmt.Errorf("session %q has already been used", e.Session)
	}
	if e.Action != "start" && view.ttl == 0 {
		return fmt.Errorf("%s requires a prior start for session %q", e.Action, e.Session)
	}
	// A shorter renewal does not truncate the previous grant.
	ttl := e.TTL
	if e.Action == "renew" {
		remaining := view.ttl - (e.At - view.at)
		if remaining <= 0 {
			return fmt.Errorf("renew scheduled after session %q expires", e.Session)
		}
		ttl = max(ttl, remaining)
	}
	views[key] = viewWindow{at: e.At, ttl: ttl}
	return nil
}

// Play drives the adapters in cfg after rc.Open. The caller owns the proxy
// and must close it when Play returns. Cancellation returns ctx.Err().
func (s Simulation) Play(ctx context.Context, cfg rc.Config) error {
	if err := s.validate(cfg); err != nil {
		return err
	}
	for _, c := range cfg.Cameras {
		if camera, ok := c.Adapter.(*sim.Camera); ok {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-camera.Ready():
			}
		}
	}
	for _, r := range cfg.Recorders {
		if recorder, ok := r.Adapter.(interface{ Ready() <-chan struct{} }); ok {
			ready := recorder.Ready()
			if ready == nil {
				continue
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ready:
			}
		}
	}

	// Anchor all offsets to the same clock so handler delays do not accumulate.
	start := time.Now()
	wait := func(at time.Duration) error {
		select {
		case <-ctx.Done():
		case <-time.After(at - time.Since(start)):
		}
		return ctx.Err()
	}
	for {
		for i, e := range s.Events {
			if err := wait(e.At); err != nil {
				return err
			}
			if err := e.apply(cfg); err != nil {
				return fmt.Errorf("simulation.events[%d] %s on %s: %w", i, e.Action, e.Camera, err)
			}
		}
		if s.RepeatEvery == 0 {
			break
		}
		if err := wait(s.RepeatEvery); err != nil {
			return err
		}
		// Resume from the current time after suspension instead of replaying missed cycles.
		start = time.Now()
	}
	if s.Duration == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	return wait(s.Duration)
}

func (e Event) apply(cfg rc.Config) error {
	c := cfg.Cameras[e.Camera].Adapter.(*sim.Camera)
	switch e.Action {
	case "motion":
		return c.Motion(*e.Active)
	case "available":
		return c.Available(*e.Active)
	case "offline":
		return c.Offline(*e.Active)
	case "stall":
		c.Stall(*e.Active)
	case "drop":
		c.Drop()
	case "start", "renew", "end":
		action := map[string]rc.Action{"start": rc.Start, "renew": rc.Renew, "end": rc.End}
		return cfg.Recorders[e.Recorder].Adapter.(*sim.Recorder).Request(rc.Demand{
			Camera: e.Camera, Session: e.Session, Action: action[e.Action], TTL: e.TTL,
		})
	}
	return nil
}
