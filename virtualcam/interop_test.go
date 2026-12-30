package virtualcam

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
	"sync/atomic"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// Keep both ephemeral ports reserved from allocation through serving. Count
// actual TCP connections so a successful reconnect cannot hide a stream reset.
type recordingListener struct {
	net.Listener
	accepts atomic.Int32
}

func (l *recordingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
	}
	return c, err
}

type loopbackDevice struct {
	*Device
	control net.Listener
	video   *recordingListener
}

func (d *loopbackDevice) Run(ctx context.Context, port rc.RecorderPort) error {
	secret, err := password(d.cfg.PasswordFile)
	if err != nil {
		return err
	}
	return d.serve(ctx, port, secret, d.control, d.video)
}

func newLoopbackDevice(t *testing.T, camera, secret string) *loopbackDevice {
	t.Helper()
	requireMedia(t)
	control, video := reservePort(t), reservePort(t)
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := New(camera, Config{
		AdvertisedHost: "127.0.0.1",
		ONVIFPort:      control.Addr().(*net.TCPAddr).Port,
		RTSPPort:       video.Addr().(*net.TCPAddr).Port,
		Username:       "recorder",
		PasswordFile:   path,
		Video:          Video{Width: 320, Height: 180, FPS: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &loopbackDevice{d, control, &recordingListener{Listener: video}}
}

// Parse the recorder-facing XML independently of the server implementation.
type soapResult struct {
	Serial  string `xml:"Body>GetDeviceInformationResponse>SerialNumber"`
	UUID    string `xml:"Body>GetDeviceInformationResponse>HardwareId"`
	Media   string `xml:"Body>GetCapabilitiesResponse>Capabilities>Media>XAddr"`
	Events  string `xml:"Body>GetCapabilitiesResponse>Capabilities>Events>XAddr"`
	Profile struct {
		Token    string `xml:"token,attr"`
		Encoding string `xml:"VideoEncoderConfiguration>Encoding"`
		FPS      int    `xml:"VideoEncoderConfiguration>RateControl>FrameRateLimit"`
	} `xml:"Body>GetProfilesResponse>Profiles"`
	URI         string `xml:"Body>GetStreamUriResponse>MediaUri>Uri"`
	SnapshotURI string `xml:"Body>GetSnapshotUriResponse>MediaUri>Uri"`
	Properties  struct {
		FilterDialect string `xml:"http://www.onvif.org/ver10/events/wsdl MessageContentFilterDialect"`
	} `xml:"Body>GetEventPropertiesResponse"`
	PullPoint string `xml:"Body>CreatePullPointSubscriptionResponse>SubscriptionReference>Address"`
	Topic     string `xml:"Body>PullMessagesResponse>NotificationMessage>Topic"`
	Motion    struct {
		Operation string `xml:"PropertyOperation,attr"`
		Item      struct {
			Name  string `xml:"Name,attr"`
			Value string `xml:"Value,attr"`
		} `xml:"Data>SimpleItem"`
	} `xml:"Body>PullMessagesResponse>NotificationMessage>Message>Message"`
}

func soapCall(t *testing.T, ctx context.Context, endpoint, secret, body string) soapResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// WS-Security PasswordDigest covers the raw nonce, creation time and
	// secret. Each SOAP request gets its own nonce, including long polls.
	var nonce [16]byte
	rand.Read(nonce[:])
	created := time.Now().UTC().Format(time.RFC3339Nano)
	digest := sha1.Sum(append(nonce[:], created+secret...))
	b64 := base64.StdEncoding.EncodeToString
	envelope := fmt.Sprintf(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
		xmlns:d="http://www.onvif.org/ver10/device/wsdl" xmlns:m="http://www.onvif.org/ver10/media/wsdl"
		xmlns:e="http://www.onvif.org/ver10/events/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"
		xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
		xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">
		<s:Header><wsse:Security><wsse:UsernameToken>
		<wsse:Username>recorder</wsse:Username>
		<wsse:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password>
		<wsse:Nonce>%s</wsse:Nonce><wsu:Created>%s</wsu:Created>
		</wsse:UsernameToken></wsse:Security></s:Header><s:Body>%s</s:Body></s:Envelope>`,
		b64(digest[:]), b64(nonce[:]), created, body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(envelope))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s returned %s for %s", endpoint, res.Status, body)
	}
	var result soapResult
	if err := xml.NewDecoder(res.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

// TestONVIFRTSPMotion exercises one complete recorder session over loopback.
// Only the camera and motion input are simulated. One FFmpeg decoder stays
// connected while both the PullPoint alarm and the actual picture change.
func TestONVIFRTSPMotion(t *testing.T) {
	runMotionScenario(t, 1, 1, sim.CameraConfig{})
}

// A motion event alone must not wake a camera that only supports attachment.
// Interrupt its video and let the source announce a second stream.
func TestSelfWakeAndRecovery(t *testing.T) {
	runMotionScenario(t, 1, 1, sim.CameraConfig{SelfWakeOnly: true})
}

// TestTwoReaderSoak is the longer virtual-camera acceptance check. Both
// decoders must observe every transition without reopening either socket.
func TestTwoReaderSoak(t *testing.T) {
	if os.Getenv("ROSETTA_SOAK") != "1" {
		t.Skip("set ROSETTA_SOAK=1 for 100 cycles with two concurrent readers")
	}
	runMotionScenario(t, 2, 100, sim.CameraConfig{})
}

func runMotionScenario(t *testing.T, readers, cycles int, source sim.CameraConfig) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(15+2*cycles)*time.Second)
	defer cancel()
	secret := rand.Text()
	device := newLoopbackDevice(t, "yard", secret)
	interval := time.Second / time.Duration(device.cfg.Video.FPS)
	source.Interval = interval
	camera := sim.NewCamera("yard", source)
	proxy, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: camera}},
		Recorders: map[string]rc.Recorder{"onvif": {Adapter: device, Cameras: []string{"yard"}}},
		Policy:    rc.Policy{Interval: interval, MotionHold: 500 * time.Millisecond},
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
	case <-time.After(10 * time.Second):
		t.Fatal("device never became ready")
	}

	// Discover the endpoints from the device service just as a recorder would.
	call := func(endpoint, body string) soapResult {
		t.Helper()
		if !strings.HasPrefix(endpoint, "http://"+device.control.Addr().String()+"/") {
			t.Fatalf("unexpected ONVIF endpoint %q", endpoint)
		}
		return soapCall(t, ctx, endpoint, secret, body)
	}
	caps := call(device.DeviceURL(), "<d:GetCapabilities/>")
	profile := call(caps.Media, "<m:GetProfiles/>").Profile
	if profile.Token == "" || profile.Encoding != "H264" {
		t.Fatalf("missing H.264 profile: %+v", profile)
	}
	uri := call(caps.Media, `<m:GetStreamUri>
		<m:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>RTSP</tt:Protocol></tt:Transport></m:StreamSetup>
		<m:ProfileToken>`+profile.Token+`</m:ProfileToken></m:GetStreamUri>`).URI
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "rtsp" || u.Host != device.video.Addr().String() || u.User != nil {
		t.Fatal("invalid or credential-bearing stream URI")
	}
	// Protect 7.4.119 stops discovery before subscribing if the filter
	// dialect is empty, even for an unfiltered motion subscription.
	properties := call(caps.Events, "<e:GetEventProperties/>").Properties
	if properties.FilterDialect != "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter" {
		t.Fatalf("unexpected motion filter dialect %q", properties.FilterDialect)
	}
	pull := call(caps.Events, `<e:CreatePullPointSubscription><e:InitialTerminationTime>PT5M</e:InitialTerminationTime></e:CreatePullPointSubscription>`).PullPoint
	expectAlarm := func(operation, state string) {
		t.Helper()
		r := call(pull, `<e:PullMessages><e:Timeout>PT2S</e:Timeout><e:MessageLimit>1</e:MessageLimit></e:PullMessages>`)
		if !strings.HasSuffix(r.Topic, ":VideoSource/MotionAlarm") || r.Motion.Operation != operation ||
			r.Motion.Item.Name != "State" || r.Motion.Item.Value != state {
			t.Fatalf("expected %s motion=%s, got %s %+v", operation, state, r.Topic, r.Motion)
		}
	}
	expectAlarm("Initialized", "false")

	// Only a disposable test credential is exposed to the child process.
	u.User = url.UserPassword("recorder", secret)
	decoders := make([]io.Reader, readers)
	for i := range decoders {
		decoders[i] = startDecoder(t, ctx, u.String(), secret)
	}

	expectVideo := func(cycle int, state rc.State) {
		t.Helper()
		// Bound a stalled decoder as well as a sequence of wrong pictures.
		timer := time.AfterFunc(5*time.Second, cancel)
		defer timer.Stop()
		for i, frames := range decoders {
			if err := waitForVideo(frames, device.cfg.Video, state); err != nil {
				t.Fatalf("cycle %d reader %d waiting for %s: %v (context %v)", cycle, i+1, state, err, ctx.Err())
			}
		}
		if u, err := proxy.Snapshot("yard"); err != nil || u.State != state {
			t.Fatalf("cycle %d expected %s, proxy reports %s: %v", cycle, state, u.State, err)
		}
	}

	expectVideo(0, rc.Sleeping)
	if stats := camera.Stats(); stats.Starts != 0 {
		t.Fatalf("a passive read opened the camera: %+v", stats)
	}
	for cycle := 1; cycle <= cycles; cycle++ {
		if err := camera.Motion(true); err != nil {
			t.Fatal(err)
		}
		expectAlarm("Changed", "true")
		if source.SelfWakeOnly {
			expectVideo(cycle, rc.Sleeping)
			if err := camera.Available(true); err != nil {
				t.Fatal(err)
			}
		}
		expectVideo(cycle, rc.Live)
		if err := camera.Motion(false); err != nil {
			t.Fatal(err)
		}
		expectAlarm("Changed", "false")
		if source.SelfWakeOnly {
			if err := camera.Offline(true); err != nil {
				t.Fatal(err)
			}
			expectVideo(cycle, rc.Unavailable)
			if err := camera.Offline(false); err != nil {
				t.Fatal(err)
			}
			if err := camera.Available(true); err != nil {
				t.Fatal(err)
			}
			expectVideo(cycle, rc.Live)
			if err := camera.Available(false); err != nil {
				t.Fatal(err)
			}
		}
		expectVideo(cycle, rc.Sleeping)
		wakes, attaches := cycle, 0
		if source.SelfWakeOnly {
			wakes, attaches = 0, 2*cycle
		}
		if stats := camera.Stats(); stats.Wakes != wakes || stats.Attaches != attaches || stats.Stops != wakes+attaches || stats.Active {
			t.Fatalf("unexpected source activity after %d cycles: %+v", cycle, stats)
		}
	}
	if n := device.video.accepts.Load(); int(n) != readers {
		t.Fatalf("expected %d RTSP connections, got %d", readers, n)
	}
}

func startDecoder(t *testing.T, ctx context.Context, uri, secret string) io.Reader {
	t.Helper()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror",
		"-rtsp_transport", "tcp", "-analyzeduration", "1", "-probesize", "32", "-threads", "1", "-i", uri,
		"-map", "0:v:0", "-pix_fmt", "gray", "-threads", "1", "-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
	frames, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Wait()
		if t.Failed() {
			t.Log(strings.ReplaceAll(diagnostics.String(), secret, "[redacted]"))
		}
	})
	return frames
}

// The bright harbor sky covers over a sixth of a live frame. The same sky
// darkens on the sleeping card. Require three consecutive decoded pictures
// from each reader. The caller checks the exact state via the proxy.
func waitForVideo(frames io.Reader, video Video, state rc.State) error {
	frame := make([]byte, video.Width*video.Height)
	for consecutive := 0; consecutive < 3; {
		if _, err := io.ReadFull(frames, frame); err != nil {
			return err
		}
		bright := 0
		for _, v := range frame {
			if v > 160 {
				bright++
			}
		}
		if (bright > len(frame)/6) == (state == rc.Live) {
			consecutive++
		} else {
			consecutive = 0
		}
	}
	return nil
}
