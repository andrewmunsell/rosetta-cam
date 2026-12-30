package eufy_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/internal/worker"
	"rosettacam/internal/worker/wire"
	"rosettacam/testkit/encoded"
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

// Only the vendor transport is synthetic. Use a real worker process, encrypted
// account store, socket, encoder and authenticated ONVIF PullPoint on loopback.
func TestMotionPullPoint(t *testing.T)  { runCamera(t, "events") }
func TestMotionLiveVideo(t *testing.T)  { runCamera(t, "motion") }
func TestMotionEndsEarly(t *testing.T)  { runCamera(t, "finish") }
func TestExternalLiveView(t *testing.T) { runCamera(t, "viewer") }

func TestFileLoginToONVIF(t *testing.T) { runCamera(t, "bootstrap") }

const marker = 168

func runCamera(t *testing.T, mode string) {
	t.Helper()
	live := mode != "events"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	check := exec.CommandContext(ctx, "node", "--input-type=module", "-e", `
        const [major, minor] = process.versions.node.split('.').map(Number)
        if (major < 24 || (major === 24 && minor < 5)) process.exit(1)
        import.meta.resolve('protobufjs')
        import.meta.resolve('@mega-yfue/eufy-sdk')`)
	_, mediaWorker := exec.LookPath("rosetta-media")
	if err := check.Run(); err != nil || mediaWorker != nil {
		const message = "requires Node >=24.5, npm ci in adapters/camera/eufy and rosetta-media"
		if os.Getenv("ROSETTA_EUFY_TEST") == "1" {
			t.Fatalf("%s (node: %v, mediaWorker: %v)", message, err, mediaWorker)
		}
		t.Skip(message)
	}

	root := t.TempDir()
	key := make([]byte, 32)
	rand.Read(key)
	keyFile := filepath.Join(root, "key")
	if err := os.WriteFile(keyFile, key, 0600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "home")
	fixture, err := filepath.Abs("test/fixture.ts")
	if err != nil {
		t.Fatal(err)
	}
	init := &wire.Init{
		Version: worker.Version, Account: "home", Devices: []string{"yard"},
		Settings: map[string]string{"country": "US", "stateDir": stateDir, "encryptionKeyFile": keyFile},
	}
	var capabilities map[string]rc.Capabilities
	if live {
		if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("ROSETTA_EUFY_TEST") != "1" {
			t.Skip("requires FFmpeg with libx265")
		}
		clip, err := encoded.Generate(ctx, rc.CodecH265, 640, 360, 1, marker)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "frame.hevc"), clip[0].Data, 0600); err != nil {
			t.Fatal(err)
		}
		init.Settings["liveDevices"] = `["yard"]`
		capabilities = map[string]rc.Capabilities{"yard": {RemoteWake: true}}
	}
	args := []string{fixture, stateDir, keyFile, mode}
	policy := rc.Policy{AlarmTimeout: 300 * time.Millisecond, MotionHold: 2 * time.Second}
	var externalView []string
	switch mode {
	case "bootstrap":
		path := filepath.Join(root, "account.credentials.json")
		data := `{"email":"fixture@example.org","password":"test-only"}`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		init.Settings["credentialsFile"] = path
		init.Settings["deviceIds"] = `{"yard":"T8160fixture"}`
	case "finish":
		// Outlast the test so only a clean upstream end can release this hold.
		policy.MotionHold = 30 * time.Second
		policy.RetryDelay = 100 * time.Millisecond
	case "viewer":
		externalView = []string{"yard"}
		init.Settings["followDevices"] = `["yard"]`
		// The external viewer should outlast this without firing a motion alarm.
		policy.MotionHold = 300 * time.Millisecond
	}
	account := worker.NewStreaming("node", args, init, capabilities, externalView...)
	camera := account.Camera("yard")
	if camera.Capabilities().RemoteWake != live {
		t.Fatal("incorrect worker wake capability")
	}
	observer := sim.NewRecorder(1)
	secret := rand.Text()
	device := loopbackCamera(t, secret)
	proxy, err := rc.Open(ctx, rc.Config{
		Cameras: map[string]rc.Camera{"yard": {Adapter: camera}},
		Recorders: map[string]rc.Recorder{
			"onvif":    {Adapter: device, Cameras: []string{"yard"}},
			"observer": {Adapter: observer, Cameras: []string{"yard"}},
		},
		Policy: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := proxy.Close(); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-device.Ready():
	case <-ctx.Done():
		t.Fatal("ONVIF service did not start")
	}

	endpoint := strings.TrimSuffix(device.DeviceURL(), "device_service")
	subscription := soap(t, ctx, endpoint+"events_service", secret, "<e:CreatePullPointSubscription/>").Address
	if !strings.HasPrefix(subscription, endpoint) {
		t.Fatalf("unexpected PullPoint address %q", subscription)
	}
	expect := func(op, value string) {
		t.Helper()
		result := soap(t, ctx, subscription, secret, `<e:PullMessages><e:Timeout>PT5S</e:Timeout><e:MessageLimit>1</e:MessageLimit></e:PullMessages>`)
		if !strings.HasSuffix(result.Topic, ":VideoSource/MotionAlarm") || result.Motion.Operation != op ||
			result.Motion.Item.Name != "State" || result.Motion.Item.Value != value {
			t.Fatalf("want motion %s=%s, got %+v", op, value, result)
		}
	}
	expect("Initialized", "false")
	var readVideo func(bool)
	calls := filepath.Join(root, "calls")
	if live {
		readVideo = rtspReader(t, ctx, device.StreamURL(), secret)
		readVideo(false)
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			t.Fatal("passive RTSP reader woke the camera")
		}
	}
	// Release the fixture only after the subscriber has consumed initial state.
	updates := observer.Observations()
	if err := os.WriteFile(filepath.Join(root, "trigger"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	slate := picture.Slate("Camera sleeping")
	if live {
		if mode == "viewer" {
			readVideo(true)
		} else {
			expect("Changed", "true")
			readVideo(true)
			expect("Changed", "false")
		}
		readVideo(false)
		if mode == "viewer" {
			// The initial false state was consumed before live view. Even a
			// brief alarm during the session would still be queued here.
			result := soap(t, ctx, subscription, secret, `<e:PullMessages><e:Timeout>PT0S</e:Timeout><e:MessageLimit>1</e:MessageLimit></e:PullMessages>`)
			if result.Topic != "" {
				t.Fatalf("app viewing caused an unexpected ONVIF event: %s", result.Topic)
			}
		}
		state, err := proxy.Snapshot("yard")
		if err != nil || state.State != rc.Sleeping || !bytes.Equal(state.Frame.JPEG, slate) {
			t.Fatalf("camera did not return to sleep after video: %s, %v", state.State, err)
		}
		want := "start\nstop\n"
		if mode == "viewer" {
			want = "start\nviewer left\nstop\n"
		}
		if data, err := os.ReadFile(calls); err != nil || string(data) != want {
			t.Fatalf("expected one wake and one stop, got %q, %v", data, err)
		}
		return
	}
	active := false
	for {
		select {
		case <-ctx.Done():
			t.Fatal("did not observe a full alarm pulse on the passive recorder")
		case u := <-updates:
			if !active && !u.Motion {
				continue
			}
			if u.State != rc.Sleeping || !bytes.Equal(u.Frame.JPEG, slate) {
				t.Fatalf("motion changed the sleeping slate to %s", u.State)
			}
			if !u.Motion {
				expect("Changed", "true")
				expect("Changed", "false")
				return
			}
			active = true
		}
	}
}

// A single authenticated RTSP client must decode H.264 across the full
// sleep/live/sleep cycle. The center of the HEVC fixture has a uniform
// gray patch that cannot be produced by any status card.
func rtspReader(t *testing.T, ctx context.Context, uri, secret string) func(bool) {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("recorder", secret)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror",
		"-rtsp_transport", "tcp", "-analyzeduration", "1", "-probesize", "32", "-threads", "1",
		"-i", u.String(), "-vf", "crop=16:16", "-pix_fmt", "gray", "-threads", "1",
		"-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
	frames, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Wait() })
	return func(live bool) {
		t.Helper()
		var patch [16 * 16]byte
		for consecutive := 0; consecutive < 3; {
			if _, err := io.ReadFull(frames, patch[:]); err != nil {
				t.Fatalf("waiting for decoded live=%t: %v (%v)", live, err, ctx.Err())
			}
			match := true
			for _, y := range patch {
				if y < marker-10 || y > marker+10 {
					match = false
					break
				}
			}
			if match == live {
				consecutive++
			} else {
				consecutive = 0
			}
		}
	}
}

func loopbackCamera(t *testing.T, secret string) *virtualcam.Device {
	t.Helper()
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	reserve := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	control := reserve()
	defer control.Close()
	video := reserve()
	defer video.Close()
	d, err := virtualcam.New("yard", virtualcam.Config{
		Username: "recorder", PasswordFile: path, AdvertisedHost: "127.0.0.1",
		ONVIFPort: control.Addr().(*net.TCPAddr).Port,
		RTSPPort:  video.Addr().(*net.TCPAddr).Port,
		Video:     virtualcam.Video{Width: 320, Height: 180, FPS: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

type eventResponse struct {
	Address string `xml:"Body>CreatePullPointSubscriptionResponse>SubscriptionReference>Address"`
	Topic   string `xml:"Body>PullMessagesResponse>NotificationMessage>Topic"`
	Motion  struct {
		Operation string `xml:"PropertyOperation,attr"`
		Item      struct {
			Name  string `xml:"Name,attr"`
			Value string `xml:"Value,attr"`
		} `xml:"Data>SimpleItem"`
	} `xml:"Body>PullMessagesResponse>NotificationMessage>Message>Message"`
}

func soap(t *testing.T, ctx context.Context, endpoint, secret, operation string) eventResponse {
	t.Helper()
	nonce := rand.Text()
	created := time.Now().UTC().Format(time.RFC3339Nano)
	hash := sha1.Sum([]byte(nonce + created + secret)) // WS-Security PasswordDigest
	b64 := base64.StdEncoding.EncodeToString
	body := fmt.Sprintf(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
       xmlns:e="http://www.onvif.org/ver10/events/wsdl"
       xmlns:se="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
       xmlns:u="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">
       <s:Header><se:Security><se:UsernameToken><se:Username>recorder</se:Username>
       <se:Nonce>%s</se:Nonce><u:Created>%s</u:Created>
       <se:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</se:Password>
       </se:UsernameToken></se:Security></s:Header><s:Body>%s</s:Body></s:Envelope>`,
		b64([]byte(nonce)), created, b64(hash[:]), operation)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/soap+xml")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("ONVIF %s: %s", operation, res.Status)
	}
	var result eventResponse
	if err := xml.NewDecoder(res.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}
