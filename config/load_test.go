package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/config"
)

func writeConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rosetta.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadBindings(t *testing.T) {
	path := writeConfig(t, `apiVersion: rosettacam/v1
policy:
  interval: 50ms
  motionHold: 30s
  alarmTimeout: 4s
  maxLive: 1m
  cooldown: 10s
  firstFrameTimeout: 5s
  stallTimeout: 2s
  retryDelay: 250ms
  eventMaxAge: 1m30s
cameras:
  front: {type: sim, group: hub-1, latency: 100ms, interval: 250ms}
  side: {type: sim, group: hub-1, selfWakeOnly: true}
recorders:
  monitor: {type: sim, cameras: [side]}
  console: {type: sim, cameras: [front], allowDemand: true}
`)
	plan, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := plan.Config
	if cfg.Policy != (rc.Policy{Interval: 50 * time.Millisecond, MotionHold: 30 * time.Second, AlarmTimeout: 4 * time.Second, MaxLive: time.Minute, Cooldown: 10 * time.Second, FirstFrameTimeout: 5 * time.Second, StallTimeout: 2 * time.Second, RetryDelay: 250 * time.Millisecond, EventMaxAge: 90 * time.Second}) {
		t.Fatalf("policy mismatch: %+v", cfg.Policy)
	}
	if cfg.Cameras["front"].Group != "hub-1" || !cfg.Cameras["front"].Adapter.Capabilities().RemoteWake || cfg.Cameras["side"].Adapter.Capabilities().RemoteWake {
		t.Fatal("incorrect source bindings")
	}
	if cfg.Recorders["monitor"].AllowDemand || !cfg.Recorders["console"].AllowDemand || cfg.Recorders["console"].Cameras[0] != "front" {
		t.Fatal("incorrect recorder scope")
	}
}

func TestLoadRejectsInvalid(t *testing.T) {
	const version = "apiVersion: rosettacam/v1\n"
	const good = version + "cameras: {yard: {type: sim}}\n"
	for name, data := range map[string]string{
		"empty":                   "",
		"malformed":               "[\n",
		"oversized":               good + "#" + strings.Repeat("a", 1<<20),
		"unknown version":         "apiVersion: rosettacam/v2\ncameras: {yard: {type: sim}}",
		"missing version":         "cameras: {yard: {type: sim}}",
		"second document":         good + "---\n" + good,
		"invalid second document": good + "---\n[",
		"unknown field":           good + "camera: {}",
		"unknown policy":          good + "policy: {motonHold: 30s}",
		"duration without units":  good + "policy: {interval: 5}",
		"bad duration":            good + "policy: {interval: fast}",
		"negative policy":         good + "policy: {cooldown: -1s}",
		"invalid id":              version + "cameras: {'bad/id': {type: sim}}",
		"duplicate id":            version + "cameras: {yard: {type: sim}, yard: {type: sim}}",
		"duplicate key":           good + "recorders: {r: {type: sim, cameras: [yard], allowDemand: true, allowDemand: false}}",
		"unsupported source":      version + "cameras: {yard: {type: eufy}}",
		"unsupported recorder":    good + "recorders: {r: {type: onvif, cameras: [yard]}}",
		"negative latency":        version + "cameras: {yard: {type: sim, latency: -1s}}",
		"unmapped camera":         good + "recorders: {r: {type: sim, cameras: [missing]}}",
		"repeated mapping":        good + "recorders: {r: {type: sim, cameras: [yard, yard]}}",
		"unknown event field":     good + "simulation: {events: [{action: motion, camera: yard, active: true, extra: 1}]}",
		"negative history":        good + "recorders: {r: {type: sim, cameras: [yard], history: -1}}",
		"sim directory":           good + "recorders: {r: {type: sim, cameras: [yard], directory: output}}",
		"unbounded capture":       good + "recorders: {r: {type: capture, cameras: [yard], directory: output}}",
		"capture demand":          good + "simulation: {duration: 1s}\nrecorders: {r: {type: capture, cameras: [yard], directory: output, allowDemand: true}}",
		"missing directory":       good + "simulation: {duration: 1s}\nrecorders: {r: {type: capture, cameras: [yard]}}",
		"same directory":          good + "simulation: {duration: 1s}\nrecorders:\n  a: {type: capture, cameras: [yard], directory: same}\n  b: {type: capture, cameras: [yard], directory: ./same}",
		"unauthorized viewer":     good + "recorders: {r: {type: sim, cameras: [yard]}}\nsimulation: {events: [{action: start, camera: yard, recorder: r, session: id, ttl: 1s}]}",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, data)
			if _, err := config.Load(path); !errors.Is(err, rc.ErrInvalid) || !strings.Contains(err.Error(), path) {
				t.Fatalf("want invalid config error with path, got %v", err)
			}
		})
	}
}
