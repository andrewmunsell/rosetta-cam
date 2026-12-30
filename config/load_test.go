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
	"rosettacam/virtualcam"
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
  front: {type: sim, group: hub-1, sim: {latency: 100ms, interval: 250ms}}
  side: {type: sim, group: hub-1, sim: {selfWakeOnly: true}}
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
		"unsupported recorder":    good + "recorders: {r: {type: unknown, cameras: [yard]}}",
		"negative latency":        version + "cameras: {yard: {type: sim, sim: {latency: -1s}}}",
		"unmapped camera":         good + "recorders: {r: {type: sim, cameras: [missing]}}",
		"repeated mapping":        good + "recorders: {r: {type: sim, cameras: [yard, yard]}}",
		"unknown event field":     good + "simulation: {events: [{action: motion, camera: yard, active: true, extra: 1}]}",
		"negative history":        good + "recorders: {r: {type: sim, cameras: [yard], sim: {history: -1}}}",
		"sim directory":           good + "recorders: {r: {type: sim, cameras: [yard], capture: {directory: output}}}",
		"unbounded capture":       good + "recorders: {r: {type: capture, cameras: [yard], capture: {directory: output}}}",
		"capture demand":          good + "simulation: {duration: 1s}\nrecorders: {r: {type: capture, cameras: [yard], capture: {directory: output}, allowDemand: true}}",
		"missing directory":       good + "simulation: {duration: 1s}\nrecorders: {r: {type: capture, cameras: [yard]}}",
		"same directory":          good + "simulation: {duration: 1s}\nrecorders:\n  a: {type: capture, cameras: [yard], capture: {directory: same}}\n  b: {type: capture, cameras: [yard], capture: {directory: ./same}}",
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

func TestONVIFBindings(t *testing.T) {
	plan, err := config.Load("../examples/protect.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b := plan.Config.Recorders["yard-device"]
	d, ok := b.Adapter.(*virtualcam.Device)
	if !ok || b.AllowDemand || d.DeviceURL() != "http://192.0.2.10:8080/onvif/device_service" || d.StreamURL() != "rtsp://192.0.2.10:8554/yard" || plan.Simulation.RepeatEvery != 30*time.Second {
		t.Fatalf("invalid example binding: %v", b)
	}

	const valid = `apiVersion: rosettacam/v1
cameras: {yard: {type: sim}, gate: {type: sim, sim: {selfWakeOnly: true}}}
recorders:
  one:
    type: onvif
    cameras: [yard]
    onvif: {advertisedHost: 192.0.2.10, username: test, passwordFile: yard.password}
  two:
    type: onvif
    cameras: [gate]
    onvif: {listenHost: 0.0.0.0, onvifPort: 8081, rtspPort: 8555, advertisedHost: 192.0.2.11, advertisedOnvifPort: 8080, advertisedRtspPort: 8554, username: test, passwordFile: gate.password}
`
	p, err := config.Load(writeConfig(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Config.Recorders["two"].Adapter.(*virtualcam.Device).StreamURL(); got != "rtsp://192.0.2.11:8554/gate" {
		t.Fatalf("incorrect external URL: %s", got)
	}
	for _, change := range [][2]string{
		{"type: onvif", "type: sim"}, {"[yard]", "[yard, gate]"}, {"[yard]", "[]"},
		{"[yard]", "[yard]\n    allowDemand: true"}, {"[yard]", "[yard]\n    history: 1"},
		{"yard.password", "''"}, {"passwordFile:", "password:"}, {"192.0.2.11", "192.0.2.10"},
		{"8081", "8554"}, {"[gate]", "[yard]"}, {"yard.password", "yard.password, video: {fps: 61}"},
		{"onvif: {advertisedHost:", "#onvif: {advertisedHost:"},
	} {
		bad := strings.Replace(valid, change[0], change[1], 1)
		if _, err := config.Load(writeConfig(t, bad)); !errors.Is(err, rc.ErrInvalid) {
			t.Errorf("accepted invalid ONVIF change %v: %v", change, err)
		}
	}
}
