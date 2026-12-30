package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/config"
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

func useConfig(t *testing.T, data string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "example file.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(configEnv, path)
	return dir
}

func TestConfigSelection(t *testing.T) {
	withoutConfig(t)
	for _, cmd := range []string{"run", "validate"} {
		if err := run(t.Context(), []string{cmd}, io.Discard); err == nil || !strings.Contains(err.Error(), configEnv) {
			t.Fatalf("expected missing config error, got %v", err)
		}
	}
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing.yaml")} {
		t.Setenv(configEnv, path)
		for _, args := range [][]string{nil, {"simulate"}, {"validate"}, {"run"}} {
			if err := run(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), configEnv) {
				t.Fatalf("bad path %q ignored for %v: %v", path, args, err)
			}
		}
	}
}

func TestExampleConfig(t *testing.T) {
	t.Setenv(configEnv, "../../examples/rosetta.yaml")
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		if err := run(t.Context(), []string{"simulate"}, &out); err != nil {
			t.Fatal(err)
		}
		log := out.String()
		for _, part := range []string{"nvr/yard  live motion=true", "viewer/yard  live motion=false", "nvr/gate  live", "yard: wakes=2 attaches=0", "gate: wakes=0 attaches=1"} {
			if !strings.Contains(log, part) {
				t.Fatalf("missing %q in %s", part, log)
			}
		}
		if strings.Contains(log, "viewer/gate") {
			t.Fatal("unmapped camera in viewer output")
		}
	})
}

func TestValidatedFileAndCapture(t *testing.T) {
	dir := useConfig(t, `apiVersion: rosettacam/v1
cameras:
  patio: {type: sim, sim: {latency: 100ms}}
  entry: {type: sim}
recorders:
  archive:
    type: capture
    cameras: [patio]
    capture: {directory: clips}
simulation:
  duration: 1s
  events:
    - {at: 250ms, camera: patio, action: motion, active: true}
`)
	var out bytes.Buffer
	if err := run(t.Context(), []string{"validate"}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "clips")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("validation wrote files")
	}
	if err := run(t.Context(), []string{"run", "-out", filepath.Join(dir, "clips")}, io.Discard); err == nil || !strings.Contains(err.Error(), "archive.capture.directory") {
		t.Fatalf("duplicate capture directory: %v", err)
	}
	extra := filepath.Join(dir, "extra")
	synctest.Test(t, func(t *testing.T) {
		if err := run(t.Context(), []string{"run", "-out", extra}, &out); err != nil {
			t.Fatal(err)
		}
	})
	for _, path := range []string{"clips/patio.jsonl", "extra/patio.jsonl", "extra/entry.jsonl"} {
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte(`"state":"sleeping"`)) || bytes.Contains(data, []byte(`"state":"live"`)) != strings.Contains(path, "patio") {
			t.Fatalf("%s wrong content: %s", path, data)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "clips", "entry.mjpeg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recorded unmapped source")
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if err := run(t.Context(), nil, io.Discard); !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected refusal to overwrite capture, got %v", err)
		}
		if time.Since(start) >= time.Second {
			t.Fatal("failed capture did not stop playback")
		}
	})
}

func TestConfigUntilStopped(t *testing.T) {
	dir := useConfig(t, "apiVersion: rosettacam/v1\ncameras: {door: {type: sim}}")
	if err := run(t.Context(), []string{"run", "-out", filepath.Join(dir, "extra")}, io.Discard); err == nil {
		t.Fatal("accepted unlimited disk recording")
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		time.AfterFunc(time.Second, cancel)
		var out bytes.Buffer
		if err := run(ctx, nil, &out); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != time.Second || !strings.Contains(out.String(), "door: wakes=0") {
			t.Fatal(out.String())
		}
	})
}

func TestConfiguredONVIFPreferences(t *testing.T) {
	dir := useConfig(t, `apiVersion: rosettacam/v1
cameras: {yard: {type: sim, sim: {interval: 50ms}}}
recorders:
  device:
    type: onvif
    cameras: [yard]
    onvif: {advertisedHost: 127.0.0.1, username: test, passwordFile: camera.password, video: {fps: auto}}
simulation:
  duration: 3s
  events:
    - {at: 1s, camera: yard, action: motion, active: true}
`)
	plan, err := config.Load(filepath.Join(dir, "example file.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Keep the actual device's optional interfaces. Observe its input
	// instead of opening sockets so the CLI runs under the test clock.
	binding := plan.Config.Recorders["device"]
	device := binding.Adapter.(*virtualcam.Device)
	input := sim.NewRecorder(64)
	binding.Adapter = struct {
		*sim.Recorder
		rc.MeasurementPreference
		rc.StatusPreference
		rc.BackgroundRenderer
	}{input, device, device, device}
	plan.Config.Recorders["device"] = binding
	synctest.Test(t, func(t *testing.T) {
		if err := runPlan(t.Context(), io.Discard, plan, ""); err != nil {
			t.Fatal(err)
		}
	})
	sleeping := 0
	for _, u := range input.History("yard") {
		if u.State == rc.Sleeping {
			sleeping++
		}
	}
	if u, ok := input.Latest("yard"); !ok || u.Measured.FPS != 20 || sleeping != 1 {
		t.Fatalf("got %d fps and %d sleeping updates, want 20 fps and one sleeping update", u.Measured.FPS, sleeping)
	}
}

func TestONVIFStartupFailure(t *testing.T) {
	dir := useConfig(t, `apiVersion: rosettacam/v1
cameras: {yard: {type: sim, snapshotSchedule: ["*/30 * * * *"]}}
recorders:
  yard-device:
    type: onvif
    cameras: [yard]
    onvif: {advertisedHost: 127.0.0.1, username: test, passwordFile: camera.password}
`)
	if err := run(t.Context(), []string{"validate"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := run(ctx, []string{"run"}, &out); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(dir, "camera.password")) || ctx.Err() != nil {
		t.Fatalf("missing relative secret should stop service promptly: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "camera.password"), []byte("bad-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, nil, &out); err == nil || strings.Contains(err.Error(), "bad-secret") || strings.Contains(out.String(), "bad-secret") || !strings.Contains(err.Error(), "yard-device") {
		t.Fatal("invalid secret was accepted or exposed")
	}
}

type failingRecorder struct {
	ready chan struct{}
	fail  chan struct{}
}

func (r failingRecorder) Ready() <-chan struct{} { return r.ready }
func (r failingRecorder) Run(ctx context.Context, port rc.RecorderPort) error {
	close(r.ready)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.fail:
		return rc.ErrUnavailable
	}
}

func TestConfiguredRecorderFailureIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broken := failingRecorder{make(chan struct{}), make(chan struct{})}
		input := sim.NewRecorder(64)
		// Wrap the observer so it goes through the same service as a real device.
		healthy := struct{ *sim.Recorder }{input}
		camera := sim.NewCamera("gate", sim.CameraConfig{})
		yard := sim.NewCamera("yard", sim.CameraConfig{})
		plan := &config.Plan{Config: rc.Config{
			Cameras: map[string]rc.Camera{
				"yard": {Adapter: yard, Group: "hub"},
				"gate": {Adapter: camera, Group: "hub"},
			},
			Recorders: map[string]rc.Recorder{
				"first":  {Adapter: broken, Cameras: []string{"yard"}},
				"second": {Adapter: healthy, Cameras: []string{"gate"}},
			},
		}}
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runPlan(ctx, &out, plan, "") }()
		synctest.Wait()
		if err := yard.Motion(true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !yard.Stats().Active {
			t.Fatal("failed to occupy shared hub before recorder failure")
		}
		close(broken.fail)
		synctest.Wait()
		if !strings.Contains(out.String(), "recorder=first unavailable") {
			t.Fatalf("no failure report: %s", &out)
		}
		if err := yard.Motion(true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s := yard.Stats(); s.Active || s.Starts != 1 {
			t.Fatalf("failed output still consumes the shared hub: %+v", s)
		}
		if err := camera.Motion(true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if u, ok := input.Latest("gate"); !ok || !u.Motion || u.State != rc.Live {
			t.Fatalf("surviving recorder: state=%s motion=%t", u.State, u.Motion)
		}
		cancel()
		if err := <-done; !errors.Is(err, rc.ErrUnavailable) || !strings.Contains(err.Error(), "first") {
			t.Fatalf("lost original recorder failure: %v", err)
		}
	})
}

func TestConfiguredLastOutputFailureExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := failingRecorder{make(chan struct{}), make(chan struct{})}
		plan := &config.Plan{Config: rc.Config{
			Cameras:   map[string]rc.Camera{"yard": {Adapter: sim.NewCamera("yard", sim.CameraConfig{})}},
			Recorders: map[string]rc.Recorder{"device": {Adapter: r, Cameras: []string{"yard"}}},
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		time.AfterFunc(time.Second, func() { close(r.fail) })
		if err := runPlan(ctx, io.Discard, plan, ""); !errors.Is(err, rc.ErrUnavailable) || ctx.Err() != nil {
			t.Fatalf("expected immediate exit on last output failure: %v", err)
		}
	})
}
