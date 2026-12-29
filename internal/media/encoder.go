// Package media clocks a virtual camera's latest JPEG through a continuous
// FFmpeg H.264 encoder. A single stream can serve many RTSP readers.
package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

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
	case c.Width < 16 || c.Width > 3840 || c.Width%2 != 0:
		return Config{}, errors.New("width must be even and between 16 and 3840")
	case c.Height < 16 || c.Height > 2160 || c.Height%2 != 0:
		return Config{}, errors.New("height must be even and between 16 and 2160")
	case c.FPS < 1 || c.FPS > 30:
		return Config{}, errors.New("fps must be between 1 and 30")
	case c.BitrateKbps < 64 || c.BitrateKbps > 50000:
		return Config{}, errors.New("bitrateKbps must be between 64 and 50000")
	}
	return c, nil
}

func (c Config) args() []string {
	fps := strconv.Itoa(c.FPS)
	bitrate := strconv.Itoa(c.BitrateKbps) + "k"
	filter := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1", c.Width, c.Height, c.Width, c.Height)
	return []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "pipe", "-threads", "1", "-f", "mjpeg",
		"-probesize", "32", "-analyzeduration", "1", "-framerate", fps, "-i", "pipe:0",
		"-map", "0:v:0", "-filter_threads", "1", "-vf", filter,
		"-c:v", "libx264", "-threads", "1", "-preset", "veryfast", "-tune", "zerolatency",
		"-profile:v", "baseline", "-pix_fmt", "yuv420p", "-bf", "0",
		"-b:v", bitrate, "-maxrate", bitrate, "-bufsize", bitrate,
		"-g", fps, "-x264-params", "aud=1:repeat-headers=1:scenecut=0",
		"-protocol_whitelist", "pipe", "-flush_packets", "1", "-f", "h264", "pipe:1",
	}
}

// Run samples latest at a fixed rate until ctx is canceled or the encoder or
// publisher fails. latest must return one immutable JPEG. publish receives a
// complete access unit of owned NAL units without start codes, with its PTS
// in 90 kHz ticks starting at zero. Both callbacks must return promptly.
func Run(ctx context.Context, cfg Config, latest func() []byte, publish func(au [][]byte, pts int64) error) error {
	cfg, err := cfg.Normalize()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	child, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := exec.CommandContext(child, "ffmpeg", cfg.args()...)
	cmd.Env = []string{"LC_ALL=C"}
	var diagnostics errorLog
	cmd.Stderr = &diagnostics
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	// The watchdog also handles a hung child that has stopped reading stdin.
	const timeout = 10 * time.Second
	watchdog := time.AfterFunc(timeout, func() { stop(errors.New("ffmpeg produced no access units for 10s")) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := feed(child, in, cfg.FPS, latest); err != nil {
			stop(err)
		}
	}()

	var n int64
	err = readStream(out, func(au [][]byte) error {
		if err := child.Err(); err != nil {
			return err
		}
		watchdog.Reset(timeout)
		pts := n * 90000 / int64(cfg.FPS)
		n++
		return publish(au, pts)
	})
	watchdog.Stop()
	stop(err)
	<-done
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cause := context.Cause(child)
	if waitErr != nil {
		return fmt.Errorf("ffmpeg: %w (%v) %s", cause, waitErr, strings.TrimSpace(diagnostics.text.String()))
	}
	return cause
}

func feed(ctx context.Context, w io.Writer, fps int, latest func() []byte) error {
	ticker := time.NewTicker(time.Second / time.Duration(fps))
	defer ticker.Stop()
	for ctx.Err() == nil {
		frame := latest()
		if len(frame) == 0 {
			return errors.New("missing input JPEG")
		}
		if _, err := w.Write(frame); err != nil {
			return fmt.Errorf("feed ffmpeg: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil
}

// Always drain stderr, retaining only an initial diagnostic.
type errorLog struct{ text strings.Builder }

func (l *errorLog) Write(b []byte) (int, error) {
	l.text.Write(b[:min(len(b), 2048-l.text.Len())])
	return len(b), nil
}
