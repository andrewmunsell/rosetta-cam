package encoded

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	rc "rosettacam"
)

func TestGeneratedGOP(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil && os.Getenv("ROSETTA_MEDIA_TEST") != "1" {
		t.Skip("requires FFmpeg with libx264 and libx265")
	}
	for _, codec := range []rc.Codec{rc.CodecH264, rc.CodecH265} {
		t.Run(string(codec), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			clip, err := Generate(ctx, codec, 320, 180, 10, 160)
			if err != nil {
				t.Fatal(err)
			}
			if len(clip) != 10 {
				t.Fatalf("got %d frames", len(clip))
			}
			var stream bytes.Buffer
			for i, packet := range clip {
				if packet.Codec != codec || packet.Keyframe != (i == 0) || packet.DTS != time.Duration(i)*100*time.Millisecond || packet.PTS != packet.DTS {
					t.Fatalf("packet %d: wrong timing or format", i)
				}
				stream.Write(packet.Data)
			}
			// Validate that a receiver can decode the whole group, including
			// the last picture, using only the in-band codec configuration.
			decoder := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-xerror", "-threads", "1", "-i", "pipe:0", "-threads", "1", "-fps_mode", "passthrough", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
			decoder.Stdin = &stream
			data, err := decoder.Output()
			if err != nil {
				t.Fatal(err)
			}
			if len(data) != 320*180*10 {
				t.Fatalf("unexpected decoded size %d", len(data))
			}
			for i := range 10 {
				if v := data[i*320*180+90*320+160]; v < 150 || v > 170 {
					t.Fatalf("frame %d marker %d", i, v)
				}
			}
		})
	}
}

func TestAttachOnlyAndDrop(t *testing.T) {
	c := NewCamera("gate")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	clip := []rc.VideoPacket{{Codec: rc.CodecH264, Keyframe: true}}
	if err := c.Stream(ctx, rc.AllowWake, nil); !errors.Is(err, rc.ErrUnsupported) {
		t.Fatal(err)
	}
	if err := c.Stream(ctx, rc.AttachOnly, nil); !errors.Is(err, rc.ErrUnavailable) {
		t.Fatal(err)
	}
	if err := c.Play(clip); err != nil {
		t.Fatal(err)
	}
	count := 0
	err := c.Stream(ctx, rc.AttachOnly, func(f rc.Frame) { count++; c.Drop() })
	if !errors.Is(err, rc.ErrUnavailable) || count != 1 {
		t.Fatalf("drop after %d frames: %v", count, err)
	}
	if err := c.Offline(true); err != nil {
		t.Fatal(err)
	}
	if err := c.Play(clip); !errors.Is(err, rc.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestBadFixtureConfiguration(t *testing.T) {
	if _, err := Generate(t.Context(), rc.CodecH264, 123, 72, 60, 90); !errors.Is(err, rc.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Generate(t.Context(), "unsupported", 128, 72, 60, 90); !errors.Is(err, rc.ErrUnsupported) {
		t.Fatal(err)
	}
}
