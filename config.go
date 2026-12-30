package rosettacam

import (
	"fmt"
	"slices"
	"time"
)

// Config binds virtual camera IDs to sources and explicitly scopes each recorder.
// Empty Recorders is valid for a snapshot-only application.
type Config struct {
	Cameras   map[string]Camera
	Recorders map[string]Recorder
	Policy    Policy
}

type Camera struct {
	Adapter CameraAdapter
	// SnapshotSchedule is a union of local five-field cron expressions.
	// An empty slice disables scheduled wakes.
	SnapshotSchedule []string
	// Group limits cameras sharing one hub to one simultaneous stream.
	// An empty group is unconstrained.
	Group string
}

type Recorder struct {
	Adapter RecorderAdapter
	Cameras []string
	// Qualities selects distinct upstream inputs for a single camera.
	// Snapshot reads the first one. An empty list follows each camera's
	// primary input without requesting an additional stream.
	Qualities []string
	// AllowDemand authorizes simulated or explicitly trusted viewing requests.
	// A passive recorder never needs this permission.
	AllowDemand bool
}

// Policy uses defaults for zero fields. Timeouts and expiry are evaluated at
// least once per frame interval. MotionHold and AlarmTimeout are independent.
type Policy struct {
	Interval          time.Duration `yaml:"interval"`
	MotionHold        time.Duration `yaml:"motionHold"`
	AlarmTimeout      time.Duration `yaml:"alarmTimeout"`
	MaxLive           time.Duration `yaml:"maxLive"`
	Cooldown          time.Duration `yaml:"cooldown"`
	FirstFrameTimeout time.Duration `yaml:"firstFrameTimeout"`
	StallTimeout      time.Duration `yaml:"stallTimeout"`
	RetryDelay        time.Duration `yaml:"retryDelay"`
	EventMaxAge       time.Duration `yaml:"eventMaxAge"`
}

func DefaultPolicy() Policy {
	return Policy{
		Interval: 100 * time.Millisecond, MotionHold: 30 * time.Second,
		AlarmTimeout: 10 * time.Second, MaxLive: 2 * time.Minute, Cooldown: 30 * time.Second,
		FirstFrameTimeout: 15 * time.Second, StallTimeout: 3 * time.Second,
		RetryDelay: time.Second, EventMaxAge: 30 * time.Second,
	}
}

func (p *Policy) defaults() error {
	d := DefaultPolicy()
	for field, def := range map[*time.Duration]time.Duration{
		&p.Interval: d.Interval, &p.MotionHold: d.MotionHold, &p.AlarmTimeout: d.AlarmTimeout,
		&p.MaxLive: d.MaxLive, &p.Cooldown: d.Cooldown, &p.FirstFrameTimeout: d.FirstFrameTimeout,
		&p.StallTimeout: d.StallTimeout, &p.RetryDelay: d.RetryDelay, &p.EventMaxAge: d.EventMaxAge,
	} {
		if *field < 0 {
			return fmt.Errorf("%w: negative duration", ErrInvalid)
		}
		if *field == 0 {
			*field = def
		}
	}
	if p.Interval < time.Millisecond || p.Interval > time.Second {
		return fmt.Errorf("%w: interval must be 1ms to 1s", ErrInvalid)
	}
	return nil
}

// Validate checks bindings and policy using only cached adapter metadata.
func (cfg Config) Validate() error {
	if err := cfg.Policy.defaults(); err != nil {
		return err
	}
	if len(cfg.Cameras) == 0 {
		return fmt.Errorf("%w: at least one camera required", ErrInvalid)
	}
	for id, c := range cfg.Cameras {
		if !ValidID(id) || c.Adapter == nil || c.Group != "" && !ValidID(c.Group) {
			return fmt.Errorf("%w: camera %q", ErrInvalid, id)
		}
	}
	background := make(map[string]bool)
	for id, r := range cfg.Recorders {
		if !ValidID(id) || r.Adapter == nil || len(r.Cameras) == 0 {
			return fmt.Errorf("%w: recorder %q", ErrInvalid, id)
		}
		_, renders := r.Adapter.(BackgroundRenderer)
		seen := map[string]bool{}
		for _, cam := range r.Cameras {
			if _, ok := cfg.Cameras[cam]; !ok || seen[cam] {
				return fmt.Errorf("%w: recorder %q mapping %q", ErrInvalid, id, cam)
			}
			seen[cam] = true
			if renders {
				background[cam] = true
			}
		}
		if len(r.Qualities) > 0 {
			if len(r.Cameras) != 1 {
				return fmt.Errorf("%w: recorder %q qualities require one camera", ErrInvalid, id)
			}
			var supported []string
			if a, ok := cfg.Cameras[r.Cameras[0]].Adapter.(QualityCameraAdapter); ok {
				supported = a.Qualities()
			}
			used := make(map[string]bool)
			for _, q := range r.Qualities {
				if !ValidID(q) || used[q] {
					return fmt.Errorf("%w: recorder %q invalid or duplicate quality %q", ErrInvalid, id, q)
				}
				if q != DefaultQuality && !slices.Contains(supported, q) {
					return fmt.Errorf("%w: recorder %q camera %q does not support quality %q", ErrInvalid, id, r.Cameras[0], q)
				}
				used[q] = true
			}
		}
	}
	for id, c := range cfg.Cameras {
		if len(c.SnapshotSchedule) == 0 {
			continue
		}
		if _, err := parseSchedule(c.SnapshotSchedule); err != nil {
			return fmt.Errorf("%w: cameras.%s.snapshotSchedule: %v", ErrInvalid, id, err)
		}
		if !c.Adapter.Capabilities().RemoteWake {
			return fmt.Errorf("%w: cameras.%s.snapshotSchedule requires an adapter that can wake the camera", ErrInvalid, id)
		}
		if _, ok := c.Adapter.(SnapshotCameraAdapter); !ok {
			return fmt.Errorf("%w: cameras.%s.snapshotSchedule requires an adapter that can capture snapshots", ErrInvalid, id)
		}
		if !background[id] {
			return fmt.Errorf("%w: cameras.%s.snapshotSchedule requires a recorder that renders backgrounds", ErrInvalid, id)
		}
	}
	return nil
}
