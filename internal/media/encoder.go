// Package media produces one continuous H.264 timeline per virtual camera.
package media

import (
	"errors"
	"strings"
)

// MaxFPS is the native worker's highest supported frame rate.
const MaxFPS = 60

// Config describes the fixed output shared by all camera states.
type Config struct {
	Width       int `yaml:"width"`
	Height      int `yaml:"height"`
	FPS         int `yaml:"fps"`
	BitrateKbps int `yaml:"bitrateKbps"`
}

// Normalize applies defaults to zero values and checks encoder limits.
func (c Config) Normalize() (Config, error) {
	if c.Width == 0 {
		c.Width = 1280
	}
	if c.Height == 0 {
		c.Height = 720
	}
	if c.FPS == 0 {
		c.FPS = 10
	}
	if c.BitrateKbps == 0 {
		c.BitrateKbps = 1500
	}
	switch {
	case min(c.Width, c.Height) < 16 || c.Width%2 != 0 || c.Height%2 != 0:
		return Config{}, errors.New("width and height must be even and at least 16")
	case max(c.Width, c.Height) > 3840 || min(c.Width, c.Height) > 2160:
		return Config{}, errors.New("video must fit within 3840×2160 or 2160×3840")
	case c.FPS < 1 || c.FPS > MaxFPS:
		return Config{}, errors.New("fps must be between 1 and 60")
	case c.BitrateKbps < 64 || c.BitrateKbps > 50000:
		return Config{}, errors.New("bitrateKbps must be between 64 and 50000")
	}
	return c, nil
}

// Always drain stderr, retaining only an initial diagnostic.
type errorLog struct{ text strings.Builder }

func (l *errorLog) Write(b []byte) (int, error) {
	l.text.Write(b[:min(len(b), 2048-l.text.Len())])
	return len(b), nil
}
