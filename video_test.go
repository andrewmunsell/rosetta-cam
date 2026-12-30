package rosettacam_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/sim"
)

// Two 64x64 solid red frames from libx264 and libx265, no B frames.
// Mix short and long Annex B start codes as cameras do.
const (
	avcHeader  = "000000016764000aacb2084d8088000003000800000300a0789132400000000168ebc3cb22c0"
	avcIDR     = "0000016588840efffee3abf814d1afa1cf77a45137aff4634fcf148f4d850d2d39d404b3a8af407781"
	avcP       = "000001419a3b10dffea78f88"
	hevcHeader = "0000000140010c01ffff01600000030090000003000003001e928090" +
		"0000000142010101600000030090000003000003001ea0208105964a924caf0168080000030008000003005040" +
		"0000014401c172b42240"
	hevcIDR = "0000012801af1180f592a87ffccc45fd7501781b0e344f"
	hevcP   = "0000010201d0097e10c623fa0a"
)

func packet(codec rc.Codec, data string) rc.Frame {
	b, err := hex.DecodeString(data)
	if err != nil {
		panic(err)
	}
	return rc.Frame{Video: &rc.VideoPacket{Codec: codec, Data: b}}
}

type packetSource struct {
	*sim.Camera
	input chan rc.Frame
}

func (c *packetSource) Stream(ctx context.Context, _ rc.OpenMode, emit func(rc.Frame)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-c.input:
			if !ok {
				return nil
			}
			emit(f)
		}
	}
}

func TestJPEGSourceDimensions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("x", sim.CameraConfig{}), make(chan rc.Frame)}
		p := open(t, rc.Config{
			Cameras:   map[string]rc.Camera{"x": {Adapter: c}},
			Recorders: map[string]rc.Recorder{"viewer": {Cameras: []string{"x"}, Adapter: backgroundSink{Recorder: sim.NewRecorder(4)}}},
		})
		defer p.Close()
		must(t, p.Wake("x", 10*sec))
		photo := picture.SlateAt("Camera", 1280, 960)
		for _, bad := range [][]byte{
			photo[:len(photo)/2], append(bytes.Clone(photo), make([]byte, 1<<20)...),
			picture.SlateAt("Wide", 4097, 64), picture.SlateAt("Large", 3100, 3100),
		} {
			c.input <- rc.Frame{JPEG: bad}
			check(t, p, "x", rc.Waking, false)
		}
		c.input <- rc.Frame{JPEG: photo}
		if u := check(t, p, "x", rc.Live, false); !bytes.Equal(u.Frame.JPEG, photo) {
			t.Fatal("lost valid full-size JPEG")
		}
		must(t, p.Release("x"))
		if u := check(t, p, "x", rc.Sleeping, false); u.Measured.Width != 1280 || u.Measured.Height != 960 {
			t.Fatal("short session did not lock the largest valid JPEG")
		}
	})
}

func TestNormalVideoEndReleasesMotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &packetSource{sim.NewCamera("x", sim.CameraConfig{}), make(chan rc.Frame)}
		p := open(t, rc.Config{Cameras: map[string]rc.Camera{"x": {Adapter: c}}})
		defer p.Close()
		must(t, c.Motion(true))
		c.input <- packet(rc.CodecH264, avcHeader+avcIDR)
		check(t, p, "x", rc.Live, true)
		close(c.input)
		check(t, p, "x", rc.Sleeping, true)
		time.Sleep(2 * sec) // longer than retryDelay, shorter than motionHold
		if u := check(t, p, "x", rc.Sleeping, true); u.Frame.Video != nil || u.Fault != "" {
			t.Fatalf("unexpected video or fault after normal end: %v", u.Fault)
		}
		c.input = make(chan rc.Frame)
		must(t, c.Motion(true))
		c.input <- packet(rc.CodecH264, avcHeader+avcIDR)
		check(t, p, "x", rc.Live, true)
	})
}

func TestVideoFramingAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		camera := &packetSource{sim.NewCamera("x", sim.CameraConfig{}), make(chan rc.Frame)}
		rec := sim.NewRecorder(32)
		proxy := open(t, rc.Config{Cameras: map[string]rc.Camera{"x": {Adapter: camera}},
			Recorders: map[string]rc.Recorder{"rec": {Adapter: rec, Cameras: []string{"x"}}},
			Policy:    rc.Policy{Interval: sec}})
		defer proxy.Close()
		must(t, proxy.Wake("x", 10*sec))
		check(t, proxy, "x", rc.Waking, false)

		// Adapters cannot label an inter picture as random access. An IDR
		// without its parameter sets is unusable for a new decoder as well.
		fake := packet(rc.CodecH264, avcP)
		fake.Video.Keyframe = true
		huge := packet(rc.CodecH264, avcHeader+avcIDR)
		huge.Video.Data = append(huge.Video.Data, make([]byte, rc.MaxVideoPacketSize)...)
		for _, f := range []rc.Frame{
			fake, huge, packet("vp9", avcHeader+avcIDR),
			packet(rc.CodecH264, avcIDR), packet(rc.CodecH265, hevcIDR),
			packet(rc.CodecH264, "01"+avcHeader+avcIDR),
			packet(rc.CodecH264, avcHeader+avcIDR+avcP),
			packet(rc.CodecH264, avcHeader+"000001e580"),
			packet(rc.CodecH265, hevcHeader+"000001280080"),
			packet(rc.CodecH265, hevcHeader+hevcIDR+"000001"),
		} {
			camera.input <- f
		}
		check(t, proxy, "x", rc.Waking, false)
		initial := packet(rc.CodecH264, avcHeader+avcIDR)
		camera.input <- initial
		live := check(t, proxy, "x", rc.Live, false)
		if initial.Video.Keyframe || initial.Video.Sequence != 0 || !live.Frame.Video.Keyframe || live.Frame.Video.Sequence != 1 {
			t.Fatal("packet metadata was not inferred independently")
		}
		live.Frame.Video.Data[0] = 255
		live.Frame.Video.Codec = "bad"
		live.Frame.JPEG[0] = 255
		seen, ok := rec.Latest("x")
		if !ok || seen.Frame.Video.Codec != rc.CodecH264 || seen.Frame.Video.Data[0] != 0 || !bytes.Equal(seen.Frame.JPEG, picture.Slate("Live video")) {
			t.Fatal("snapshot modification leaked into recorder")
		}
		seen.Frame.Video.Data[0] = 255
		if check(t, proxy, "x", rc.Live, false).Frame.Video.Data[0] != 0 {
			t.Fatal("recorder modified source")
		}

		// Send faster than the image clock. Preserve decode order even if
		// presentation timestamps differ. Do not duplicate on timer ticks.
		for i := range 5 {
			f := packet(rc.CodecH264, avcP)
			f.Video.PTS, f.Video.DTS = time.Duration(5-i)*time.Millisecond, time.Duration(i)*time.Millisecond
			camera.input <- f
		}
		time.Sleep(sec)
		synctest.Wait()
		h := rec.History("x")
		if len(h) != 8 {
			t.Fatalf("got %d updates, want 2 state transitions and 6 packets", len(h))
		}
		for i, u := range h[3:] {
			v := u.Frame.Video
			if v.Sequence != uint64(i+2) || v.Keyframe || v.PTS != time.Duration(5-i)*time.Millisecond || v.DTS != time.Duration(i)*time.Millisecond {
				t.Fatalf("wrong packet metadata at %d: %+v", i, v)
			}
		}
		must(t, camera.Motion(true))
		if v := check(t, proxy, "x", rc.Live, true).Frame.Video; v.Sequence != 6 {
			t.Fatal("alarm changed video sequence")
		}

		// A corrupted packet or codec change requires a new random access point.
		camera.input <- packet(rc.CodecH264, "000001")
		camera.input <- packet(rc.CodecH264, avcP)
		camera.input <- packet(rc.CodecH265, hevcP)
		if v := check(t, proxy, "x", rc.Live, true).Frame.Video; v.Sequence != 6 {
			t.Fatal("accepted unsynchronized packet")
		}
		hevc := packet(rc.CodecH265, hevcHeader+hevcIDR)
		hevc.JPEG = picture.Live("x", 1)
		camera.input <- hevc
		switched := check(t, proxy, "x", rc.Live, true).Frame
		if !bytes.Equal(switched.JPEG, hevc.JPEG) || switched.Video.Codec != rc.CodecH265 || !switched.Video.Keyframe || switched.Video.Sequence <= 7 {
			t.Fatal("missing HEVC recovery point or preview")
		}
		camera.input <- packet(rc.CodecH265, hevcP)
		if v := check(t, proxy, "x", rc.Live, true).Frame.Video; v.Keyframe || v.Sequence != switched.Video.Sequence+1 {
			t.Fatal("missing HEVC inter picture")
		}
		must(t, camera.Offline(true))
		if u := check(t, proxy, "x", rc.Unavailable, true); u.Frame.Video != nil || bytes.Equal(u.Frame.JPEG, hevc.JPEG) {
			t.Fatal("stale frame after disconnect")
		}
		must(t, camera.Offline(false))
		check(t, proxy, "x", rc.Waking, true)
		camera.input <- packet(rc.CodecH265, hevcP)
		check(t, proxy, "x", rc.Waking, true)
		camera.input <- hevc
		check(t, proxy, "x", rc.Live, true)
	})
}

func TestSlowVideoSubscriberKeepsAlarmAndResumesAtKeyframe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		camera := &packetSource{sim.NewCamera("x", sim.CameraConfig{}), make(chan rc.Frame)}
		healthy := sim.NewRecorder(40)
		ready := make(chan struct{})
		delayed := sim.NewRecorder(40)
		slow := recorderFunc(func(ctx context.Context, port rc.RecorderPort) error {
			select {
			case <-ready:
			case <-ctx.Done():
				return ctx.Err()
			}
			return delayed.Run(ctx, port)
		})
		p := open(t, rc.Config{
			Cameras: map[string]rc.Camera{"x": {Adapter: camera}},
			Recorders: map[string]rc.Recorder{
				"healthy": {Adapter: healthy, Cameras: []string{"x"}},
				"slow":    {Adapter: slow, Cameras: []string{"x"}},
			},
		})
		defer p.Close()
		must(t, p.Wake("x", time.Second))
		check(t, p, "x", rc.Waking, false)
		camera.input <- packet(rc.CodecH264, avcHeader+avcIDR)
		for range 30 {
			camera.input <- packet(rc.CodecH264, avcP)
			synctest.Wait()
		}
		must(t, camera.Motion(true))
		check(t, p, "x", rc.Live, true)
		close(ready)
		synctest.Wait()
		camera.input <- packet(rc.CodecH264, avcHeader+avcIDR)
		check(t, p, "x", rc.Live, true)
		history := delayed.History("x")
		if len(history) < 4 || len(history) >= len(healthy.History("x")) {
			t.Fatalf("unexpected slow queue length %d", len(history))
		}
		last := history[len(history)-1]
		alarm := history[len(history)-2]
		before := history[len(history)-3]
		if !alarm.Motion || alarm.Frame.Video.Sequence <= before.Frame.Video.Sequence+1 || !last.Frame.Video.Keyframe || last.Frame.Video.Sequence != 32 {
			t.Fatal("missing gap, control edge or recovery picture")
		}
		if len(healthy.History("x")) != 35 {
			t.Fatal("healthy subscriber missed packets")
		}
		for i, u := range healthy.History("x")[2:33] {
			if u.Frame.Video.Sequence != uint64(i+1) {
				t.Fatal("slow subscriber affected healthy one")
			}
		}
		time.Sleep(31 * time.Second)
		if u := check(t, p, "x", rc.Sleeping, false); u.Frame.Video != nil {
			t.Fatal("sleep retained compressed video")
		}
	})
}

// Compressed input bypasses the JPEG sample clock. A late packet must not
// extend a request or reset a timeout that has already elapsed between ticks.
func TestVideoBetweenClockTicksHonorsDeadlines(t *testing.T) {
	const deadline = 50 * time.Millisecond
	for _, tc := range []struct {
		name       string
		ttl, stall time.Duration
		want       rc.State
	}{
		{"expired lease", deadline, sec, rc.Sleeping},
		{"stalled source", sec, deadline, rc.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				camera := &packetSource{sim.NewCamera("x", sim.CameraConfig{}), make(chan rc.Frame)}
				rec := sim.NewRecorder(10)
				p := open(t, rc.Config{
					Cameras:   map[string]rc.Camera{"x": {Adapter: camera}},
					Recorders: map[string]rc.Recorder{"rec": {Adapter: rec, Cameras: []string{"x"}}},
					Policy:    rc.Policy{Interval: sec, StallTimeout: tc.stall},
				})
				defer p.Close()
				must(t, p.Wake("x", tc.ttl))
				camera.input <- packet(rc.CodecH264, avcHeader+avcIDR)
				check(t, p, "x", rc.Live, false)
				time.Sleep(2 * deadline)
				camera.input <- packet(rc.CodecH264, avcP)
				check(t, p, "x", tc.want, false)
				for _, u := range rec.History("x") {
					if v := u.Frame.Video; v != nil && v.Sequence > 1 {
						t.Fatal("recorder received expired video")
					}
				}
			})
		})
	}
}
