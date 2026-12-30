package virtualcam

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
)

// Route both wake reasons through the core. Each pull ends normally so
// the next trigger starts a separate camera session at a different rate.
type triggerCamera struct {
	events chan rc.Event
	video  chan *rc.VideoPacket
}

func (c triggerCamera) Capabilities() rc.Capabilities { return rc.Capabilities{RemoteWake: true} }

func (c triggerCamera) Watch(ctx context.Context, emit func(rc.Event)) error {
	emit(rc.Event{Kind: rc.Offline})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event := <-c.events:
			emit(event)
		}
	}
}

func (c triggerCamera) Stream(ctx context.Context, mode rc.OpenMode, emit func(rc.Frame)) error {
	if mode != rc.AllowWake {
		return rc.ErrUnsupported
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case v := <-c.video:
			if v == nil {
				return nil
			}
			emit(rc.Frame{Video: v})
		}
	}
}

func TestFirstRealVideoLocksProfileRate(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("ROSETTA_MEDIA_TEST") != "1" {
		t.Skip("requires ffmpeg with libx264")
	}
	for _, tc := range []struct {
		name          string
		first, second rc.EventKind
		policy        DynamicTiming
	}{
		{"motion then app", rc.Motion, rc.ExternalView, TimingAuto},
		{"app then motion", rc.ExternalView, rc.Motion, TimingNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			secret := rand.Text()
			d := newLoopbackDevice(t, "yard", secret)
			cfg := d.cfg
			cfg.Video.FPS, cfg.DynamicTiming = 0, tc.policy
			var err error
			d.Device, err = New("yard", cfg)
			if err != nil {
				t.Fatal(err)
			}
			cam := triggerCamera{make(chan rc.Event, 4), make(chan *rc.VideoPacket)}
			p, err := rc.Open(ctx, rc.Config{
				Cameras:   map[string]rc.Camera{"yard": {Adapter: cam}},
				Recorders: map[string]rc.Recorder{"device": {Adapter: d, Cameras: []string{"yard"}}},
				Policy:    rc.Policy{Interval: 20 * time.Millisecond, RetryDelay: 50 * time.Millisecond},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			select {
			case <-d.Ready():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			media := soapCall(t, ctx, d.DeviceURL(), secret, "<d:GetCapabilities/>").Media
			rate := func() int { return soapCall(t, ctx, media, secret, "<m:GetProfiles/>").Profile.FPS }
			wait := func(state rc.State, fps int) {
				t.Helper()
				for {
					u, err := p.Snapshot("yard")
					if err == nil && u.State == state && rate() == fps {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatalf("waiting for %s at %d fps, state %s: %v", state, fps, u.State, err)
					case <-time.After(25 * time.Millisecond):
					}
				}
			}
			send := func(packet *rc.VideoPacket) {
				t.Helper()
				select {
				case cam.video <- packet:
				case <-ctx.Done():
					t.Fatal("camera did not open on trigger")
				}
			}
			wait(rc.Sleeping, 10)
			pull := func(trigger rc.EventKind, before, fps int) {
				t.Helper()
				clip, err := encoded.Generate(ctx, rc.CodecH264, 320, 180, fps, 140)
				if err != nil {
					t.Fatal(err)
				}
				cam.events <- rc.Event{Kind: trigger, Active: true}
				wait(rc.Waking, before)
				for j := range 20 {
					v := clip[j%len(clip)]
					v.PTS = time.Duration(j) * time.Second / time.Duration(fps)
					v.DTS = v.PTS
					send(&v)
					time.Sleep(time.Second / time.Duration(fps))
				}
				wait(rc.Live, 15)
				send(nil)
				cam.events <- rc.Event{Kind: trigger, Active: false}
				wait(rc.Sleeping, 15)
			}
			pull(tc.first, 10, 15)
			pull(tc.second, 15, 20)
		})
	}
}
