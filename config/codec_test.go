package config_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/config"
)

const simCodecs = `apiVersion: rosettacam/v1
cameras:
  yard: {type: sim, sim: {codec: h264, interval: 20ms}}
  gate: {type: sim, sim: {codec: h265, interval: 20ms}}
  jpeg: {type: sim, sim: {codec: jpeg}}
simulation:
  events:
    - {camera: yard, action: motion, active: true}
    - {camera: gate, action: stall, active: true}
`

func TestSimulatorCodecValidation(t *testing.T) {
	t.Setenv("PATH", "")
	if _, err := config.Load(writeConfig(t, simCodecs)); err != nil {
		t.Fatalf("validation should not require FFmpeg: %v", err)
	}
	const bad = "apiVersion: rosettacam/v1\ncameras: {yard: {type: sim, sim: {codec: av1}}}\n"
	if _, err := config.Load(writeConfig(t, bad)); !errors.Is(err, rc.ErrInvalid) {
		t.Fatalf("unexpected validation result: %v", err)
	}
}

func TestSimulatorCodecPlayback(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("ROSETTA_MEDIA_TEST") != "1" {
		t.Skip("requires FFmpeg with libx264 and libx265")
	}
	plan, err := config.Load(writeConfig(t, simCodecs))
	if err != nil {
		t.Fatal(err)
	}
	for id, codec := range map[string]rc.Codec{"yard": rc.CodecH264, "gate": rc.CodecH265} {
		t.Run(id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var frames []rc.Frame
			err := plan.Config.Cameras[id].Adapter.Stream(ctx, rc.AllowWake, func(f rc.Frame) {
				frames = append(frames, f)
				if len(frames) == 11 {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) || len(frames) != 11 {
				t.Fatalf("got %d frames, stream returned %v", len(frames), err)
			}
			for i, f := range frames {
				v := f.Video
				if v == nil || v.Codec != codec || v.Keyframe != (i%10 == 0) || len(v.Data) == 0 ||
					v.PTS != time.Duration(i)*20*time.Millisecond || v.DTS != v.PTS {
					t.Fatalf("frame %d has wrong timing or format", i)
				}
			}
			if !bytes.Equal(frames[0].Video.Data, frames[10].Video.Data) {
				t.Fatal("expected the same keyframe on loop")
			}
		})
	}
}
