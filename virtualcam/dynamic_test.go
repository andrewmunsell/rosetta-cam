package virtualcam

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
)

// Keep one reader open through shared and exclusive playback, including a
// real transcode. Measure the RTP timeline rather than local arrival jitter.
func TestDynamicRTSPCadence(t *testing.T) {
	for _, policy := range []DynamicTiming{TimingAuto, TimingAlways, TimingNever} {
		t.Run(string(policy), func(t *testing.T) { checkDynamicTiming(t, policy, policy == TimingAlways) })
	}
}

func TestCalibrateFixedRTSP(t *testing.T) {
	checkDynamicTiming(t, TimingNever, true)
}

func checkDynamicTiming(t *testing.T, policy DynamicTiming, calibrate bool) {
	if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("ROSETTA_MEDIA_TEST") != "1" {
		t.Skip("requires ffmpeg with libx264")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	secret := rand.Text()
	device := newLoopbackDevice(t, "yard", secret)
	device.cfg.DynamicTiming = policy
	camera := encoded.NewCamera("yard")
	sourceFPS := 10
	if calibrate {
		cfg := device.cfg
		cfg.Video = Video{}
		cfg.MainStream = "detail"
		cfg.Streams = map[string]Stream{
			"detail":  {Video: Video{Width: 320, Height: 180}},
			"preview": {Video: Video{Width: 160, Height: 90, FPS: 5}},
		}
		var err error
		device.Device, err = New("yard", cfg)
		if err != nil {
			t.Fatal(err)
		}
		sourceFPS = 15
		if policy == TimingNever {
			sourceFPS = 60
		}
	}
	clip, err := encoded.Generate(ctx, rc.CodecH264, 320, 180, sourceFPS, 192)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: camera}},
		Recorders: map[string]rc.Recorder{"device": {Adapter: device, Cameras: []string{"yard"}}},
		Policy:    rc.Policy{Interval: 50 * time.Millisecond},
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
		t.Fatal("device not ready")
	}

	play := func(query string) (*gortsplib.Client, <-chan uint32) {
		t.Helper()
		u, err := base.ParseURL(device.StreamURL() + query)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("recorder", secret)
		tcp := gortsplib.ProtocolTCP
		c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &tcp}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		desc, _, err := c.Describe(u)
		if err != nil {
			t.Fatal(err)
		}
		var f *format.H264
		m := desc.FindFormat(&f)
		if m == nil {
			t.Fatal("missing H.264")
		}
		if _, err := c.Setup(desc.BaseURL, m, 0, 0); err != nil {
			t.Fatal(err)
		}
		timestamps := make(chan uint32, 512)
		c.OnPacketRTP(m, f, func(p *rtp.Packet) {
			if p.Marker { // one sample per access unit, including fragmented IDRs
				select {
				case timestamps <- p.Timestamp:
				case <-ctx.Done():
				}
			}
		})
		if _, err := c.Play(nil); err != nil {
			t.Fatal(err)
		}
		return c, timestamps
	}

	// A change may interrupt a partial second or replace a sleeping image.
	// Wait for consecutive intervals after the transition.
	expect := func(stage string, pts <-chan uint32, step uint32, count int) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		var last, delta uint32
		first := true
		for matched := 0; matched < count; {
			select {
			case ts := <-pts:
				if !first {
					delta = ts - last
					if delta == 0 || delta > 90000 {
						t.Fatalf("%s: RTP timeline jumped by %d ticks", stage, delta)
					}
					if delta == step {
						matched++
					} else {
						matched = 0
					}
				}
				first, last = false, ts
			case <-timeout:
				t.Fatalf("%s: expected %d ticks per frame, last delta %d", stage, step, delta)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}

	const query = "?videozfpsmode=dynamic&videozminfps=1"
	step := uint32(90000 / device.cfg.Video.FPS)
	if calibrate {
		plain, before := play("")
		_, low := play("/preview")
		if policy == TimingNever {
			expect("initial fixed", before, 9000, 3)
		} else {
			expect("forced dynamic for plain reader", before, 90000, 2)
		}
		if err := camera.Play(clip); err != nil {
			t.Fatal(err)
		}
		disconnected := make(chan struct{})
		go func() { _ = plain.Wait(); close(disconnected) }()
		select {
		case <-disconnected:
		case <-time.After(5 * time.Second):
			t.Fatal("automatic profile did not restart")
		}
		_, main := play("")
		expect("auto-measured main", main, uint32(90000/sourceFPS), 7)
		expect("fixed preview ceiling", low, 18000, 5)
		if err := camera.Sleep(); err != nil {
			t.Fatal(err)
		}
		if policy == TimingNever {
			expect("calibrated fixed sleep", main, uint32(90000/sourceFPS), 22)
			expect("calibrated preview sleep", low, 18000, 6)
		} else {
			expect("auto-measured return to sleep", main, 90000, 1)
		}
		if n := device.video.accepts.Load(); n != 3 {
			t.Fatalf("unexpected connection count %d", n)
		}
		return
	}
	switch policy {
	case TimingNever:
		_, requested := play(query)
		expect("forced fixed despite request", requested, step, 4)
		return
	}
	_, dynamic := play(query)
	expect("sleep", dynamic, 90000, 2)
	plain, fixed := play("")
	expect("mixed dynamic reader", dynamic, step, 4)
	expect("mixed plain reader", fixed, step, 4)
	plain.Close()
	expect("alone again", dynamic, 90000, 1)

	if err := camera.Play(clip); err != nil {
		t.Fatal(err)
	}
	expect("live camera", dynamic, uint32(90000/sourceFPS), 4)
	if err := camera.Sleep(); err != nil {
		t.Fatal(err)
	}
	expect("return to sleep", dynamic, 90000, 2)
	if n := device.video.accepts.Load(); n != 2 {
		t.Fatalf("expected two RTSP connections throughout, got %d", n)
	}
}
