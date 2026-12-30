package virtualcam

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
)

// TestEncodedCameraTransitions follows one RTSP decoder across independent
// pulls, a mid-stream resolution change, transport loss and camera recovery.
func TestEncodedCameraTransitions(t *testing.T) {
	intel := os.Getenv("ROSETTA_INTEL_TEST")
	for _, program := range []string{"ffmpeg", "rosetta-media"} {
		if _, err := exec.LookPath(program); err != nil {
			if intel != "" || os.Getenv("ROSETTA_MEDIA_TEST") == "1" {
				t.Fatal(err)
			}
			t.Skipf("requires %s in PATH", program)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	generate := func(codec rc.Codec, width, height, fps int, marker uint8) []rc.VideoPacket {
		t.Helper()
		clip, err := encoded.Generate(ctx, codec, width, height, fps, marker)
		if err != nil {
			t.Fatal(err)
		}
		return clip
	}
	h264 := generate(rc.CodecH264, 1920, 1080, 10, 224)
	hevc := generate(rc.CodecH265, 640, 360, 30, 184)
	large := generate(rc.CodecH265, 2560, 1440, 8, 88)

	camera := encoded.NewCamera("yard")
	secret := rand.Text()
	device := newLoopbackDevice(t, "yard", secret)
	if intel != "" {
		device.cfg.Acceleration = Acceleration{Backend: "intel", Device: intel, Fallback: "disabled"}
	}
	proxy, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: camera}},
		Recorders: map[string]rc.Recorder{"onvif": {Adapter: device, Cameras: []string{"yard"}}},
		Policy:    rc.Policy{Interval: 50 * time.Millisecond, RetryDelay: 1500 * time.Millisecond},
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
		t.Fatal("virtual camera failed to start")
	}
	u, err := url.Parse(device.StreamURL())
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("recorder", secret)
	frames := startDecoder(t, ctx, u.String(), secret)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Zero identifies a plain card. On sleep after live video, the same
	// gray patch must return as a darker, stationary background.
	expect := func(state rc.State, marker int) {
		t.Helper()
		timer := time.AfterFunc(6*time.Second, cancel)
		defer timer.Stop()
		video := device.cfg.Video
		pixels := make([]byte, video.Width*video.Height)
		// An IDR repeated indefinitely would pass a marker-only check. Require
		// visible movement outside the patch to exercise inter-picture decoding.
		first := make([]byte, len(pixels))
		moving := false
		for matched := 0; matched < 3 || state == rc.Live && !moving; {
			if _, err := io.ReadFull(frames, pixels); err != nil {
				t.Fatalf("waiting for %s marker %d: %v (%v)", state, marker, err, ctx.Err())
			}
			bright, changed := 0, 0
			for i, v := range pixels {
				if d := int(v) - int(first[i]); d < -30 || d > 30 {
					changed++
				}
				if v > 100 {
					bright++
				}
			}
			value := int(pixels[(video.Height/2)*video.Width+video.Width/3])
			if marker == 0 && bright < len(pixels)/12 || marker != 0 && value >= marker-12 && value <= marker+12 {
				if matched == 0 {
					copy(first, pixels)
				} else if changed > len(pixels)/400 {
					moving = true
				}
				matched++
			} else {
				matched, moving = 0, false
			}
		}
		if state == rc.Sleeping && moving {
			t.Fatal("sleeping picture is still moving")
		}
		current, err := proxy.Snapshot("yard")
		if err != nil || current.State != state {
			t.Fatalf("expected %s, got %s with fault %s: %v", state, current.State, current.Fault, err)
		}
	}

	expect(rc.Sleeping, 0)
	check(camera.Motion(true))
	check(camera.Play(h264))
	expect(rc.Live, 224)
	check(camera.Motion(false))
	check(camera.Sleep())
	expect(rc.Sleeping, 224*65/100)
	check(camera.Play(hevc))
	expect(rc.Live, 184)
	check(camera.Play(large))
	expect(rc.Live, 88)
	checkEncodedSnapshot(t, ctx, device, secret, 88)
	camera.Drop()
	expect(rc.Unavailable, 0)
	expect(rc.Live, 88)
	check(camera.Offline(true))
	expect(rc.Unavailable, 0)
	check(camera.Offline(false))
	check(camera.Play(h264))
	expect(rc.Live, 224)
	// Swap inputs before sleeping. A card retained from the first session
	// or from the first frame of this one has the wrong patch.
	check(camera.Play(hevc))
	expect(rc.Live, 184)
	check(camera.Sleep())
	expect(rc.Sleeping, 184*65/100)
	if n := device.video.accepts.Load(); n != 1 {
		t.Fatalf("expected one RTSP connection, got %d", n)
	}
}

// Request a live preview through HTTP Digest. A sleeping card or a preview
// retained from an earlier input cannot contain this clip's marker.
func checkEncodedSnapshot(t *testing.T, ctx context.Context, device *loopbackDevice, secret string, marker int) {
	t.Helper()
	img := digestSnapshot(t, ctx, device, secret, "/snapshot.jpg")
	if img.Bounds().Dx() != 480 || img.Bounds().Dy() != 270 {
		t.Fatalf("unexpected snapshot geometry %v", img.Bounds())
	}
	v := int(color.GrayModel.Convert(img.At(240, 135)).(color.Gray).Y)
	if v < marker-10 || v > marker+10 {
		t.Fatalf("JPEG marker %d, expected %d", v, marker)
	}
}

func digestSnapshot(t *testing.T, ctx context.Context, device *loopbackDevice, secret, path string) image.Image {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+device.control.Addr().String()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	probe.Body.Close()
	nonce := regexp.MustCompile(`nonce="([^"]+)"`).FindStringSubmatch(probe.Header.Get("WWW-Authenticate"))
	if probe.StatusCode != http.StatusUnauthorized || len(nonce) != 2 {
		t.Fatal("expected snapshot digest challenge")
	}
	hash := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
	digest := hash(hash("recorder:Rosetta Cam:"+secret) + ":" + nonce[1] + ":00000001:abcdef:auth:" + hash("GET:"+path))
	req.Header.Set("Authorization", fmt.Sprintf(`Digest username="recorder", realm="Rosetta Cam", nonce="%s", uri="%s", algorithm=MD5, qop=auth, nc=00000001, cnonce="abcdef", response="%s"`, nonce[1], path, digest))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("snapshot returned %d", res.StatusCode)
	}
	img, err := jpeg.Decode(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return img
}
