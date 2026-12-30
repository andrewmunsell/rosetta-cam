package sim_test

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

func TestQualitySelectionBeforeWake(t *testing.T) {
	clip := func(context.Context) ([]rc.VideoPacket, error) {
		t.Fatal("validation started a generator")
		return nil, nil
	}
	clips := map[string]func(context.Context) ([]rc.VideoPacket, error){
		"low": clip, "high": clip, "default": clip, "bad/id": clip, "empty": nil,
	}
	c := sim.NewCamera("yard", sim.CameraConfig{QualityClips: clips})
	clear(clips)
	if got := c.Qualities(); !slices.Equal(got, []string{"high", "low"}) {
		t.Fatalf("supported qualities: %v", got)
	}
	for _, tc := range []struct {
		ids []string
		err error
	}{
		{nil, rc.ErrInvalid},
		{[]string{"bad/id"}, rc.ErrInvalid},
		{[]string{"high", "high"}, rc.ErrInvalid},
		{[]string{"low", "unknown"}, rc.ErrUnsupported},
		{[]string{"empty"}, rc.ErrUnsupported},
	} {
		err := c.StreamQualities(t.Context(), rc.AllowWake, tc.ids, func(string, rc.Frame) {})
		if err != tc.err {
			t.Fatalf("%v: got %v, want %v", tc.ids, err, tc.err)
		}
	}
	if c.Stats().Starts != 0 {
		t.Fatal("invalid selection opened camera")
	}
}

func TestQualityClipsShareOneSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tick = 100 * time.Millisecond
		var generated []byte
		clip := func(marker byte, length int) func(context.Context) ([]rc.VideoPacket, error) {
			return func(context.Context) ([]rc.VideoPacket, error) {
				generated = append(generated, marker)
				packets := make([]rc.VideoPacket, length)
				for i := range packets {
					packets[i] = rc.VideoPacket{Codec: rc.CodecH264, Data: []byte{marker, byte(i)}, Keyframe: i == 0}
				}
				return packets, nil
			}
		}
		c := sim.NewCamera("yard", sim.CameraConfig{
			Interval: tick, Latency: tick,
			QualityClips: map[string]func(context.Context) ([]rc.VideoPacket, error){
				"large": clip(1, 2), "small": clip(2, 3), "unused": clip(3, 1),
			},
		})
		ids := []string{"small", "default", "large"}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		count := 0
		err := c.StreamQualities(ctx, rc.AllowWake, ids, func(id string, frame rc.Frame) {
			step := count / len(ids)
			if id != ids[count%len(ids)] || time.Since(start) != time.Duration(step+1)*tick {
				t.Fatalf("unexpected order or timing: %s at %s, frame %d", id, time.Since(start), count)
			}
			if id == "default" {
				if frame.Video != nil || len(frame.JPEG) == 0 {
					t.Fatal("default JPEG missing")
				}
			} else {
				marker, length := byte(1), 2
				if id == "small" {
					marker, length = 2, 3
				}
				v := frame.Video
				if v == nil || v.Data[0] != marker || v.Data[1] != byte(step%length) ||
					v.Keyframe != (step%length == 0) || v.PTS != time.Duration(step)*tick || v.DTS != v.PTS {
					t.Fatalf("wrong packet %s at step %d: %+v", id, step, v)
				}
			}
			count++
			if count == 13 {
				cancel() // stop between qualities in the same tick
			}
		})
		if err != context.Canceled || count != 13 || !slices.Equal(generated, []byte{2, 1}) {
			t.Fatalf("err=%v frames=%d generators=%v", err, count, generated)
		}
		if stats := c.Stats(); stats != (sim.CameraStats{Starts: 1, Stops: 1, Wakes: 1, Frames: 13}) {
			t.Fatalf("unexpected session counts: %+v", stats)
		}
	})
}
