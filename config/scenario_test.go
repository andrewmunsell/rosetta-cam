package config

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

func scenarioConfig() rc.Config {
	return rc.Config{
		Cameras: map[string]rc.Camera{
			"yard": {Adapter: sim.NewCamera("yard", sim.CameraConfig{})},
			"gate": {Adapter: sim.NewCamera("gate", sim.CameraConfig{SelfWakeOnly: true})},
		},
		Recorders: map[string]rc.Recorder{
			"passive": {Adapter: sim.NewRecorder(1), Cameras: []string{"yard"}},
			"viewer":  {Adapter: sim.NewRecorder(80), Cameras: []string{"yard", "gate"}, AllowDemand: true},
			"other":   {Adapter: sim.NewRecorder(1), Cameras: []string{"gate"}, AllowDemand: true},
		},
		Policy: rc.Policy{MaxLive: 3 * time.Second},
	}
}

func TestScenarioValidation(t *testing.T) {
	cfg := scenarioConfig()
	on := true
	start := Event{Camera: "yard", Action: "start", Recorder: "viewer", Session: "one", TTL: time.Second}
	end := Event{Camera: "yard", Action: "end", Recorder: "viewer", Session: "one"}
	renew := start
	renew.Action = "renew"
	for name, event := range map[string]Event{
		"negative":           {Camera: "yard", Action: "drop", At: -1},
		"after duration":     {Camera: "yard", Action: "drop", At: time.Second},
		"unknown camera":     {Camera: "missing", Action: "drop"},
		"unknown action":     {Camera: "yard", Action: "unknown"},
		"missing active":     {Camera: "yard", Action: "motion"},
		"extra active":       {Camera: "yard", Action: "drop", Active: &on},
		"extra session":      {Camera: "gate", Action: "available", Active: &on, Session: "one"},
		"unknown recorder":   {Camera: "yard", Action: "start", Recorder: "missing", Session: "one", TTL: time.Second},
		"passive recorder":   {Camera: "yard", Action: "start", Recorder: "passive", Session: "one", TTL: time.Second},
		"unmapped camera":    {Camera: "yard", Action: "start", Recorder: "other", Session: "one", TTL: time.Second},
		"self wake only":     {Camera: "gate", Action: "start", Recorder: "viewer", Session: "one", TTL: time.Second},
		"missing session":    {Camera: "yard", Action: "start", Recorder: "viewer", TTL: time.Second},
		"missing ttl":        {Camera: "yard", Action: "start", Recorder: "viewer", Session: "one"},
		"ttl exceeds limit":  {Camera: "yard", Action: "start", Recorder: "viewer", Session: "one", TTL: 4 * time.Second},
		"viewer active":      {Camera: "yard", Action: "start", Recorder: "viewer", Session: "one", TTL: time.Second, Active: &on},
		"renew before start": renew,
	} {
		t.Run(name, func(t *testing.T) {
			s := Simulation{Duration: time.Second, Events: []Event{event}}
			if err := s.validate(cfg); !errors.Is(err, rc.ErrInvalid) || !strings.Contains(err.Error(), "events[0]") {
				t.Fatalf("expected indexed invalid event, got %v", err)
			}
		})
	}
	for _, events := range [][]Event{
		{{Camera: "yard", Action: "drop", At: time.Second}, start},
		{start, start}, {start, end, start}, {start, end, renew},
		{start, {At: time.Second, Camera: "yard", Action: "renew", Recorder: "viewer", Session: "one", TTL: time.Second}},
		{start, {Camera: "yard", Action: "end", Recorder: "viewer", Session: "one", TTL: time.Second}},
	} {
		if err := (Simulation{Events: events}).validate(cfg); !errors.Is(err, rc.ErrInvalid) {
			t.Errorf("accepted invalid sequence %+v", events)
		}
	}
	if err := (Simulation{Duration: -1}).validate(cfg); !errors.Is(err, rc.ErrInvalid) {
		t.Fatal("accepted negative duration")
	}
}

func TestScenarioPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := scenarioConfig()
		ctx := t.Context()
		proxy, err := rc.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		on, off := true, false
		s := Simulation{Duration: 3 * time.Second, Events: []Event{
			{Camera: "gate", Action: "motion", Active: &on},
			{Camera: "gate", Action: "available", Active: &on},
			{Camera: "yard", Action: "start", Recorder: "viewer", Session: "test", TTL: time.Second},
			{At: 500 * time.Millisecond, Camera: "gate", Action: "motion", Active: &off},
			{At: 500 * time.Millisecond, Camera: "yard", Action: "renew", Recorder: "viewer", Session: "test", TTL: 2 * time.Second},
			{At: time.Second, Camera: "gate", Action: "available", Active: &off},
			{At: 1500 * time.Millisecond, Camera: "yard", Action: "end", Recorder: "viewer", Session: "test"},
			{At: 2 * time.Second, Camera: "yard", Action: "offline", Active: &on},
			{At: 2500 * time.Millisecond, Camera: "yard", Action: "offline", Active: &off},
		}}
		begin := time.Now()
		if err := s.Play(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if elapsed := time.Since(begin); elapsed != s.Duration {
			t.Fatalf("elapsed %v", elapsed)
		}
		for id, c := range cfg.Cameras {
			stats := c.Adapter.(*sim.Camera).Stats()
			if stats.Active || stats.Stops != 1 || id == "gate" && stats.Attaches != 1 || id == "yard" && stats.Wakes != 1 {
				t.Fatalf("%s stats %+v", id, stats)
			}
		}
		var renewed, outage, motion bool
		viewer := cfg.Recorders["viewer"].Adapter.(*sim.Recorder)
		for _, u := range viewer.History("yard") {
			renewed = renewed || u.At.Sub(begin) > time.Second && u.State == rc.Live
			outage = outage || u.State == rc.Unavailable
		}
		for _, u := range viewer.History("gate") {
			motion = motion || u.Motion && u.State == rc.Live
		}
		if !renewed || !outage || !motion {
			t.Fatalf("renewed=%t outage=%t motion=%t", renewed, outage, motion)
		}
	})
}

func TestScenarioCancellation(t *testing.T) {
	for _, step := range []string{"before open", "unbounded", "pending event"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := scenarioConfig()
				if step != "before open" {
					proxy, err := rc.Open(t.Context(), cfg)
					if err != nil {
						t.Fatal(err)
					}
					defer proxy.Close()
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				s := Simulation{}
				if step == "pending event" {
					s.Events = []Event{{At: 2 * time.Second, Camera: "yard", Action: "drop"}}
				}
				if err := s.Play(ctx, cfg); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestScenarioFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := scenarioConfig()
		cfg.Policy.MaxLive = 0 // exercise the default limit
		cfg.Policy.StallTimeout = 200 * time.Millisecond
		cfg.Policy.RetryDelay = 200 * time.Millisecond
		proxy, err := rc.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		on, off := true, false
		s := Simulation{Duration: 2 * time.Second, Events: []Event{
			{Camera: "yard", Action: "start", Recorder: "viewer", Session: "one", TTL: 2 * time.Second},
			{At: 300 * time.Millisecond, Camera: "yard", Action: "stall", Active: &on},
			{At: 600 * time.Millisecond, Camera: "yard", Action: "stall", Active: &off},
			{At: time.Second, Camera: "yard", Action: "drop"},
			{At: 1300 * time.Millisecond, Camera: "yard", Action: "offline", Active: &on},
			{At: 1500 * time.Millisecond, Camera: "yard", Action: "start", Recorder: "viewer", Session: "two", TTL: 2 * time.Second},
		}}
		err = s.Play(t.Context(), cfg)
		if !errors.Is(err, rc.ErrUnavailable) || !strings.Contains(err.Error(), "events[5]") {
			t.Fatalf("expected indexed playback failure, got %v", err)
		}
		seen := map[string]bool{}
		for _, u := range cfg.Recorders["viewer"].Adapter.(*sim.Recorder).History("yard") {
			seen[u.Fault] = true
		}
		if !seen["stalled"] || !seen["stream_ended"] {
			t.Fatalf("missing faults %v", seen)
		}
	})
}

func TestRepeatingCameraSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := scenarioConfig()
		cfg.Policy.MotionHold = 300 * time.Millisecond
		p, err := rc.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		on := true
		s := Simulation{RepeatEvery: time.Second, Events: []Event{{Camera: "yard", Action: "motion", Active: &on}}}
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		if err := s.Play(ctx, cfg); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if got := cfg.Cameras["yard"].Adapter.(*sim.Camera).Stats(); got.Wakes != 3 || got.Active {
			t.Fatal(got)
		}
	})
	for _, s := range []Simulation{
		{RepeatEvery: time.Second},
		{RepeatEvery: time.Second, Duration: time.Second, Events: []Event{{Action: "drop", Camera: "yard"}}},
		{RepeatEvery: time.Second, Events: []Event{{At: time.Second, Action: "drop", Camera: "yard"}}},
		{RepeatEvery: time.Second, Events: []Event{{Action: "start", Camera: "yard", Recorder: "viewer", Session: "x", TTL: time.Second}}},
	} {
		if err := s.validate(scenarioConfig()); !errors.Is(err, rc.ErrInvalid) {
			t.Fatal("accepted invalid loop", s)
		}
	}
}
