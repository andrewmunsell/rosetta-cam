package eufy_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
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
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

// Only the vendor transport is synthetic. Use a real worker process, encrypted
// account store, socket, encoder and authenticated ONVIF PullPoint on loopback.
func TestMotionPullPoint(t *testing.T) {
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
	account := worker.New("node", []string{fixture, stateDir, keyFile}, &wire.Init{
		Version: worker.Version, Account: "home", Devices: []string{"yard"},
		Settings: map[string]string{"country": "US", "stateDir": stateDir, "encryptionKeyFile": keyFile},
	})
	camera := account.Camera("yard")
	if camera.Capabilities().RemoteWake {
		t.Fatal("event-only camera advertises wake")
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
		Policy: rc.Policy{AlarmTimeout: 300 * time.Millisecond},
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
	// Release the fixture only after the subscriber has consumed initial state.
	updates := observer.Observations()
	if err := os.WriteFile(filepath.Join(root, "trigger"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	slate := picture.Slate("Camera sleeping")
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
