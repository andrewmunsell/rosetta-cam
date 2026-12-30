package virtualcam

import (
	"context"
	"crypto/rand"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// A recorder discovers two cameras at one IP. A motion pulse changes only the
// first endpoint's PullPoint and picture, including for readers joining late.
func TestTwoCamerasOneHost(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	type endpoint struct {
		id, secret, subscription, stream string
		source                           *sim.Camera
		device                           *loopbackDevice
	}
	cfg := rc.Config{Cameras: make(map[string]rc.Camera), Recorders: make(map[string]rc.Recorder)}
	add := func(id string, options sim.CameraConfig) *endpoint {
		secret := rand.Text()
		e := &endpoint{id: id, secret: secret, source: sim.NewCamera(id, options), device: newLoopbackDevice(t, id, secret)}
		cfg.Cameras[id] = rc.Camera{Adapter: e.source}
		cfg.Recorders[id] = rc.Recorder{Adapter: e.device, Cameras: []string{id}}
		return e
	}
	yard := add("yard", sim.CameraConfig{})
	gate := add("gate", sim.CameraConfig{SelfWakeOnly: true})
	yard.device.cfg.HideCameraName = true
	gate.device.cfg.DisableActivityIndicator = true
	if yard.device.Conflicts(gate.device.Device) || yard.device.uuid == gate.device.uuid || yard.device.mac == gate.device.mac {
		t.Fatal("shared host must allow independent endpoints and identities")
	}
	proxy, err := rc.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := proxy.Close(); err != nil {
			t.Error(err)
		}
	}()

	const pull = "<e:PullMessages><e:Timeout>PT2S</e:Timeout><e:MessageLimit>1</e:MessageLimit></e:PullMessages>"
	check := func(e, other *endpoint) {
		t.Helper()
		d := e.device
		select {
		case <-ctx.Done():
			t.Fatalf("%s failed to start", e.id)
		case <-d.Ready():
		}
		host := "http://" + d.control.Addr().String() + "/"
		call := func(endpoint, body string) soapResult {
			t.Helper()
			if !strings.HasPrefix(endpoint, host) {
				t.Fatalf("%s advertised wrong control address %q", e.id, endpoint)
			}
			return soapCall(t, ctx, endpoint, e.secret, body)
		}
		info := call(d.DeviceURL(), "<d:GetDeviceInformation/>")
		if info.Serial != e.id || info.UUID != d.uuid {
			t.Fatalf("wrong identity for %s: %s (%s)", e.id, info.Serial, info.UUID)
		}
		caps := call(d.DeviceURL(), "<d:GetCapabilities/>")
		uri := call(caps.Media, "<m:GetStreamUri/>").URI
		if uri != "rtsp://"+d.video.Addr().String()+"/"+e.id {
			t.Fatalf("wrong stream address for %s", e.id)
		}
		expectRejected(t, uri, other.secret, base.StatusUnauthorized)
		expectRejected(t, "rtsp://"+d.video.Addr().String()+"/"+other.id, e.secret, base.StatusNotFound)
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("recorder", e.secret)
		e.stream = u.String()
		e.subscription = call(caps.Events, "<e:CreatePullPointSubscription/>").PullPoint
		if initial := call(e.subscription, pull); initial.Motion.Operation != "Initialized" || initial.Motion.Item.Value != "false" {
			t.Fatalf("%s: expected initial motion=false", e.id)
		}
	}

	check(yard, gate)
	check(gate, yard)

	// Opposite choices for the name and indicator must remain independent
	// even when the two cameras share encoder settings.
	for e, name := range map[*endpoint]string{yard: "", gate: "gate"} {
		img := digestSnapshot(t, ctx, e.device, e.secret, "/snapshot.jpg")
		checkSnapshotName(t, img, name)
		left, _, _, _ := img.At(291, 22).RGBA()
		right, _, _, _ := img.At(297, 22).RGBA()
		diff := int(left>>8) - int(right>>8)
		if (diff > 65 || diff < -65) != (e == yard) {
			t.Fatalf("incorrect indicator for %s, block contrast %d", e.id, diff)
		}
	}

	if err := yard.source.Motion(true); err != nil {
		t.Fatal(err)
	}
	if alarm := soapCall(t, ctx, yard.subscription, yard.secret, pull); alarm.Motion.Operation != "Changed" || alarm.Motion.Item.Value != "true" {
		t.Fatal("yard missed motion alarm")
	}
	live := startDecoder(t, ctx, yard.stream, yard.secret)
	idle := startDecoder(t, ctx, gate.stream, gate.secret)
	if err := waitForVideo(live, yard.device.cfg.Video, rc.Live); err != nil {
		t.Fatalf("yard live stream: %v", err)
	}
	if err := waitForVideo(idle, gate.device.cfg.Video, rc.Sleeping); err != nil {
		t.Fatalf("gate sleeping stream: %v", err)
	}
	if u, err := proxy.Snapshot("gate"); err != nil || u.Motion || u.State != rc.Sleeping || gate.source.Stats().Starts != 0 {
		t.Fatal("motion affected the other source")
	}
	if other := soapCall(t, ctx, gate.subscription, gate.secret, strings.Replace(pull, "PT2S", "PT0S", 1)); other.Topic != "" {
		t.Fatal("motion leaked into the other PullPoint")
	}
}

func expectRejected(t *testing.T, uri, secret string, want base.StatusCode) {
	t.Helper()
	u, err := base.ParseURL(uri)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("recorder", secret)
	client := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, ReadTimeout: 3 * time.Second}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, res, err := client.Describe(u); err == nil || res == nil || res.StatusCode != want {
		t.Fatalf("expected RTSP %d for mismatched credential or camera mount", want)
	}
}
