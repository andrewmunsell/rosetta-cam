// Package eufy binds the optional Eufy account worker to the Go proxy.
// Neither constructing a binding nor validating YAML starts Node or contacts Eufy.
package eufy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"

	rc "rosettacam"
	"rosettacam/internal/worker"
	"rosettacam/internal/worker/wire"
)

// Account contains file references and local aliases only.
type Account struct {
	Name              string   `json:"name"`
	Country           string   `json:"country"`
	StateDir          string   `json:"stateDir"`
	EncryptionKeyFile string   `json:"encryptionKeyFile"`
	Devices           []string `json:"-"`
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

func (a Account) Bind() map[string]rc.CameraAdapter {
	w := worker.New("node", []string{script("watch.ts")}, &wire.Init{
		Account: a.Name, Devices: a.Devices,
		Settings: map[string]string{
			"country": a.Country, "stateDir": a.StateDir, "encryptionKeyFile": a.EncryptionKeyFile,
		},
	})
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
