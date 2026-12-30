package media

import (
	"bytes"
	"context"
	"image/jpeg"

	rc "rosettacam"
)

// BackgroundJPEG extracts a private image for status artwork, without a live
// encoder or playback clock. A compressed input must be independently decodable.
func BackgroundJPEG(ctx context.Context, frame rc.Frame, accel Acceleration) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if frame.Video == nil {
		data := frame.JPEG
		if len(data) > 1<<20 {
			return nil, rc.ErrInvalid
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width != 480 || cfg.Height != 270 {
			return nil, rc.ErrInvalid
		}
		if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
			return nil, rc.ErrInvalid
		}
		return data, nil
	}
	if !frame.Video.Keyframe || len(frame.Video.Data) == 0 || len(frame.Video.Data) > rc.MaxVideoPacketSize {
		return nil, rc.ErrInvalid
	}
	a, err := accel.Normalize()
	if err != nil {
		return nil, err
	}
	decode := func(backend string) ([]byte, error) {
		// STILL uses the decoded picture's geometry, independent of output profiles.
		cfg, _ := (Config{}).Normalize()
		n, err := startNative(ctx, cfg, backend, a.Device)
		if err != nil {
			return nil, err
		}
		defer n.close()
		if err := n.feed(frame); err != nil {
			return nil, err
		}
		data, err := n.exchange(still, nil)
		if err == nil && len(data) == 0 {
			return nil, rc.ErrUnavailable
		}
		return data, err
	}
	backend := a.preferred()
	data, err := decode(backend)
	if err != nil && ctx.Err() == nil && backend == "intel" && a.Fallback == "software" {
		data, err = decode("software")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}
