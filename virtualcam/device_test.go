package virtualcam

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

func reservePort(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func requireMedia(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rosetta-media"); err != nil {
		if os.Getenv("ROSETTA_MEDIA_TEST") == "1" {
			t.Fatal(err)
		}
		t.Skip("use make test to include native media tests")
	}
}

func localDevice(t *testing.T, ctl, video net.Listener) *Device {
	t.Helper()
	requireMedia(t)

	cfg := exampleConfig()
	cfg.AdvertisedHost = "127.0.0.1"
	cfg.ONVIFPort = ctl.Addr().(*net.TCPAddr).Port
	cfg.RTSPPort = video.Addr().(*net.TCPAddr).Port
	cfg.PasswordFile = filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(cfg.PasswordFile, []byte("temporary-camera-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := New("yard", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestFailedBindReleasesControlPort(t *testing.T) {
	ctl, video := reservePort(t), reservePort(t)
	d := localDevice(t, ctl, video)
	ctl.Close()
	if err := d.Run(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "RTSP") {
		t.Fatalf("expected RTSP bind error, got %v", err)
	}
	l, err := net.Listen("tcp4", ctl.Addr().String())
	if err != nil {
		t.Fatalf("leaked control listener: %v", err)
	}
	l.Close()
}

func TestSignalShutdown(t *testing.T) {
	ctl, video := reservePort(t), reservePort(t)
	d := localDevice(t, ctl, video)
	ctl.Close()
	video.Close()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	p, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: sim.NewCamera("yard", sim.CameraConfig{})}},
		Recorders: map[string]rc.Recorder{"camera": {Adapter: d, Cameras: []string{"yard"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.Ready():
	case <-time.After(10 * time.Second):
		t.Fatalf("device never ready: %v", p.Close())
	}
	cancel(errors.New("interrupt signal received"))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []net.Addr{ctl.Addr(), video.Addr()} {
		l, err := net.Listen("tcp4", addr.String())
		if err != nil {
			t.Fatalf("leaked listener: %v", err)
		}
		l.Close()
	}
}
