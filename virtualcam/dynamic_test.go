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
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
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
			"detail":  {},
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

	play := func(query string, width, height, fps int) (*gortsplib.Client, <-chan uint32) {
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
		// Check both the SDP seen by a new viewer and the parameter sets
		// sent to existing readers through subsequent input changes.
		checkSPS := func(data []byte) {
			var sps h264.SPS
			if err := sps.Unmarshal(data); err != nil {
				t.Errorf("invalid H.264 SPS: %v", err)
			} else if sps.Width() != width || sps.Height() != height || sps.FPS() != float64(fps) {
				t.Errorf("H.264 SPS is %dx%d at %g fps, want %dx%d at %d fps", sps.Width(), sps.Height(), sps.FPS(), width, height, fps)
			}
		}
		checkSPS(f.SPS)
		decoder, err := f.CreateDecoder()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Setup(desc.BaseURL, m, 0, 0); err != nil {
			t.Fatal(err)
		}
		timestamps := make(chan uint32, 512)
		c.OnPacketRTP(m, f, func(p *rtp.Packet) {
			au, ts, err := decoder.Decode2(p)
			if err == rtph264.ErrMorePacketsNeeded || err == rtph264.ErrNonStartingPacketAndNoPrevious {
				return
			}
			if err != nil {
				t.Errorf("invalid H.264 RTP packet: %v", err)
				return
			}
			for _, nal := range au {
				if h264.NALUType(nal[0]&31) == h264.NALUTypeSPS {
					checkSPS(nal)
				}
			}
			select {
			case timestamps <- ts:
			case <-ctx.Done():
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
		plain, before := play("", 1280, 720, 10)
		_, low := play("/preview", 160, 90, 5)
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
		_, main := play("", 320, 180, sourceFPS)
		expect("auto-measured main", main, uint32(90000/sourceFPS), 7)
		// Changing the upstream size after calibration must scale the next
		// clip into the locked format without interrupting either reader.
		small, err := encoded.Generate(ctx, rc.CodecH264, 160, 90, sourceFPS, 96)
		if err != nil {
			t.Fatal(err)
		}
		if err := camera.Play(small); err != nil {
			t.Fatal(err)
		}
		for range len(low) {
			<-low
		}
		expect("fixed preview ceiling", low, 18000, 5)
		checkEncodedSnapshot(t, ctx, device, secret, 96)
		if err := camera.Sleep(); err != nil {
			t.Fatal(err)
		}
		for range len(main) {
			<-main
		}
		if policy == TimingNever {
			expect("calibrated fixed sleep", main, uint32(90000/sourceFPS), 22)
			expect("calibrated preview sleep", low, 18000, 6)
		} else {
			expect("auto-measured return to sleep", main, 90000, 1)
		}
		if b := digestSnapshot(t, ctx, device, secret, "/snapshot.jpg").Bounds(); b.Dx() != 320 || b.Dy() != 180 {
			t.Fatalf("sleeping snapshot did not retain the measured resolution: %v", b)
		}
		if n := device.video.accepts.Load(); n != 3 {
			t.Fatalf("unexpected connection count %d", n)
		}
		return
	}
	switch policy {
	case TimingNever:
		_, requested := play(query, 320, 180, 20)
		expect("forced fixed despite request", requested, step, 4)
		return
	}
	_, dynamic := play(query, 320, 180, 20)
	expect("sleep", dynamic, 90000, 2)
	plain, fixed := play("", 320, 180, 20)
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
