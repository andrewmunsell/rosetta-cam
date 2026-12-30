package config

import (
	"context"
	"fmt"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/encoded"
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

type simCamera struct {
	Codec        rc.Codec      `yaml:"codec"`
	SelfWakeOnly bool          `yaml:"selfWakeOnly"`
	Latency      time.Duration `yaml:"latency"`
	Interval     time.Duration `yaml:"interval"`
}

// Encoded simulators offer three independent inputs. Different center
// patches make a routing error visible even after downscaling.
var simQualities = map[string]struct {
	video  virtualcam.Video
	marker uint8
}{
	"high":   {virtualcam.Video{Width: 1280, Height: 720, FPS: 10, BitrateKbps: 1500}, 220},
	"medium": {virtualcam.Video{Width: 640, Height: 360, FPS: 10, BitrateKbps: 650}, 152},
	"low":    {virtualcam.Video{Width: 320, Height: 180, FPS: 10, BitrateKbps: 250}, 80},
}

func (c *simCamera) bind(id string) (rc.CameraAdapter, map[string]virtualcam.Video, error) {
	if c == nil {
		c = &simCamera{}
	}
	qualities := make(map[string]virtualcam.Video)
	if c.Latency < 0 || c.Interval < 0 {
		return nil, nil, fmt.Errorf("cameras.%s: latency and interval must be nonnegative", id)
	}
	opts := sim.CameraConfig{SelfWakeOnly: c.SelfWakeOnly, Latency: c.Latency, Interval: c.Interval}
	switch c.Codec {
	case "", "jpeg":
	case rc.CodecH264, rc.CodecH265:
		opts.QualityClips = make(map[string]func(context.Context) ([]rc.VideoPacket, error))
		for name, tier := range simQualities {
			qualities[name] = tier.video
			opts.QualityClips[name] = func(ctx context.Context) ([]rc.VideoPacket, error) {
				v := tier.video
				return encoded.Generate(ctx, c.Codec, v.Width, v.Height, v.FPS, tier.marker)
			}
		}
		opts.Clip = func(ctx context.Context) ([]rc.VideoPacket, error) {
			marker := uint8(224)
			if c.Codec == rc.CodecH265 {
				marker = 136
			}
			return encoded.Generate(ctx, c.Codec, 1280, 720, 10, marker)
		}
	default:
		return nil, nil, fmt.Errorf("cameras.%s.sim.codec: expected jpeg, h264 or h265", id)
	}
	return sim.NewCamera(id, opts), qualities, nil
}
