// Package eufy binds the optional Eufy account worker to the Go proxy.
// Neither constructing a binding nor validating YAML starts Node or contacts Eufy.
package eufy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"

	rc "rosettacam"
	"rosettacam/internal/worker"
	"rosettacam/internal/worker/wire"
)

// Account contains file references and device configuration. Only the worker reads secrets.
type Account struct {
	Name              string            `json:"name"`
	Country           string            `json:"country"`
	StateDir          string            `json:"stateDir"`
	EncryptionKeyFile string            `json:"encryptionKeyFile"`
	CredentialsFile   string            `json:"-"`
	DevicesFile       string            `json:"-"`
	DeviceIDs         map[string]string `json:"-"`
	Devices           []string          `json:"-"`
	// FollowDevices opts assigned cameras into following external viewers.
	FollowDevices []string `json:"-"`
}

// Use the source tree for untrimmed development builds and the fixed image
// installation for release builds. Never look for plugins in a writable CWD.
func script(name string) string {
	_, file, _, ok := runtime.Caller(0)
	if ok && filepath.IsAbs(file) {
		return filepath.Join(filepath.Dir(file), "src", name)
	}
	return filepath.Join("/opt/rosetta/adapters/camera/eufy/src", name)
}

func (a Account) workerInit() (*wire.Init, map[string]rc.Capabilities) {
	init := &wire.Init{
		Account: a.Name, Devices: a.Devices,
		Settings: map[string]string{
			"country": a.Country, "stateDir": a.StateDir, "encryptionKeyFile": a.EncryptionKeyFile,
		},
	}
	if a.CredentialsFile != "" {
		init.Settings["credentialsFile"] = a.CredentialsFile
	}
	if os.Getenv("ROSETTA_CAM_TRACE_PERFORMANCE") == "1" {
		init.Settings["tracePerformance"] = "1"
	}
	if a.DevicesFile != "" {
		init.Settings["devicesFile"] = a.DevicesFile
	}
	if len(a.DeviceIDs) > 0 {
		ids, _ := json.Marshal(a.DeviceIDs)
		init.Settings["deviceIds"] = string(ids)
	}
	caps := make(map[string]rc.Capabilities, len(a.Devices))
	var follow []string
	for _, alias := range a.Devices {
		caps[alias] = rc.Capabilities{RemoteWake: true}
		if slices.Contains(a.FollowDevices, alias) {
			follow = append(follow, alias)
		}
	}
	if len(follow) > 0 {
		slices.Sort(follow)
		aliases, _ := json.Marshal(follow)
		init.Settings["followDevices"] = string(aliases)
	}
	return init, caps
}

// Validate checks the encoded binding without accessing files or the SDK.
func (a Account) Validate() error {
	init, _ := a.workerInit()
	return worker.ValidateInit(init)
}

func (a Account) Bind() map[string]rc.CameraAdapter {
	init, caps := a.workerInit()
	w := worker.NewStreaming("node", []string{script("watch.ts")}, init, caps, a.FollowDevices...)
	if init.Settings["tracePerformance"] == "1" {
		w.TraceOutput = func() io.Writer { return &traceWriter{logger: log.Default()} }
	}
	out := make(map[string]rc.CameraAdapter, len(a.Devices))
	for _, alias := range a.Devices {
		out[alias] = boundCamera{w.Camera(alias)}
	}
	return out
}

type boundCamera struct{ rc.CameraAdapter }

// SDK 0.8.0's snapshotStored returns a push thumbnail and snapshotLive
// itself collects a live burst. Use a private pull for a fresh image.
func (c boundCamera) CaptureSnapshot(ctx context.Context, samples rc.StreamSamples) (rc.Frame, error) {
	return rc.SnapshotFromStream(ctx, c.CameraAdapter, samples)
}

// Pair leaves all credentials with the child on its private terminal.
func (a Account) Pair(ctx context.Context, out io.Writer) error {
	if len(a.Devices) == 0 {
		return errors.New("assign at least one camera alias to this account before pairing")
	}
	input, err := json.Marshal(struct {
		Account Account  `json:"account"`
		Devices []string `json:"devices"`
	}{a, slices.Sorted(slices.Values(a.Devices))})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", "--disable-warning=ExperimentalWarning", script("pair.ts"), string(input))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, os.Stderr
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("Eufy pairing failed: %w", err)
	}
	return nil
}
