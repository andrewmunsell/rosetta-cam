// Package eufy binds the optional Eufy account worker to the Go proxy.
// Neither constructing a binding nor validating YAML starts Node or contacts Eufy.
package eufy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	// LiveDevices and SnapshotDevices authorize independent uses of the
	// same private SDK media socket. Leave both empty for events only.
	LiveDevices     []string `json:"-"`
	SnapshotDevices []string `json:"-"`
	// FollowDevices opts a subset of LiveDevices into following external viewers.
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

// Derive the Go capabilities and the worker's allowlist from the same set.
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
	if a.DevicesFile != "" {
		init.Settings["devicesFile"] = a.DevicesFile
	}
	if len(a.DeviceIDs) > 0 {
		ids, _ := json.Marshal(a.DeviceIDs)
		init.Settings["deviceIds"] = string(ids)
	}
	caps := make(map[string]rc.Capabilities)
	for _, alias := range a.Devices {
		permissions := rc.Capabilities{
			RemoteWake:   slices.Contains(a.LiveDevices, alias),
			SnapshotWake: slices.Contains(a.SnapshotDevices, alias),
		}
		if permissions.RemoteWake || permissions.SnapshotWake {
			caps[alias] = permissions
		}
	}
	if len(caps) > 0 {
		media := slices.Sorted(maps.Keys(caps))
		aliases, _ := json.Marshal(media) // []string always encodes
		init.Settings["liveDevices"] = string(aliases)
		var follow []string
		for _, alias := range media {
			if caps[alias].RemoteWake && slices.Contains(a.FollowDevices, alias) {
				follow = append(follow, alias)
			}
		}
		if len(follow) > 0 {
			aliases, _ := json.Marshal(follow)
			init.Settings["followDevices"] = string(aliases)
		}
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
	out := make(map[string]rc.CameraAdapter, len(a.Devices))
	for _, alias := range a.Devices {
		out[alias] = w.Camera(alias)
	}
	return out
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
