package picture

import (
	"bytes"
	"image"
	"image/jpeg"
)

// ValidateJPEG checks the worker's allocation bounds before decoding the
// entire picture. A valid header alone doesn't rule out a truncated frame.
func ValidateJPEG(data []byte) (image.Config, bool) {
	if len(data) == 0 || len(data) > 1<<20 {
		return image.Config{}, false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		max(cfg.Width, cfg.Height) > 4096 || cfg.Width*cfg.Height > 4096*2304 {
		return image.Config{}, false
	}
	_, err = jpeg.Decode(bytes.NewReader(data))
	return cfg, err == nil
}
