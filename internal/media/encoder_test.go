package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
)

func TestNormalize(t *testing.T) {
	if cfg, err := (Config{}).Normalize(); err != nil || cfg != (Config{1280, 720, 10, 1500}) {
		t.Fatalf("defaults %+v: %v", cfg, err)
	}
	for _, c := range []Config{{Width: 3840, Height: 2160}, {Width: 2160, Height: 3840}, {Width: 1440, Height: 2560}} {
		if _, err := c.Normalize(); err != nil {
			t.Errorf("rejected %+v: %v", c, err)
		}
	}
	for _, c := range []Config{{Width: 641}, {Height: 271}, {Width: 2162, Height: 2162}, {Height: 3842}, {Width: 3842}, {Width: 8}, {FPS: MaxFPS + 1}, {FPS: -1}, {BitrateKbps: 5}, {BitrateKbps: 50001}} {
		if _, err := c.Normalize(); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestNativeH264(t *testing.T) {
	requireWorker(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264")
	}
	cfg := Config{Width: 640, Height: 360, FPS: 20, BitrateKbps: 1500}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	frames := [][]byte{picture.Slate("Camera sleeping"), picture.Slate("Waking camera"), picture.Live("yard", 1), picture.Slate("Unavailable"), picture.Slate("Camera sleeping")}
	n, err := startNative(ctx, cfg, "software", "")
	if err != nil {
		t.Fatal(err)
	}
	defer n.close()
	var wire bytes.Buffer
	for count := range 25 {
		if err := n.feed(rc.Frame{JPEG: frames[count/5]}); err != nil {
			t.Fatal(err)
		}
		au, err := n.encode()
		if err != nil {
			t.Fatal(err)
		}
		var sps, pps, idr bool
		for _, nal := range au {
			switch nal[0] & 31 {
			case 7:
				sps = len(nal) > 1 && nal[1] == 66 // baseline
			case 8:
				pps = true
			case 5:
				idr = true
			}
			wire.Write([]byte{0, 0, 0, 1})
			wire.Write(nal)
		}
		if idr != (count%cfg.FPS == 0) || idr && (!sps || !pps) {
			t.Fatalf("frame %d: bad random access point (SPS=%t PPS=%t IDR=%t)", count, sps, pps, idr)
		}
	}
	// Confirm one decoder can follow every transition and see the live picture.
	decode := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror", "-f", "h264", "-i", "pipe:0", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	decode.Stdin = &wire
	var log bytes.Buffer
	decode.Stderr = &log
	raw, err := decode.Output()
	size := cfg.Width * cfg.Height
	if err != nil || len(raw) != 25*size {
		t.Fatalf("decoded %d bytes: %v %s", len(raw), err, log.String())
	}
	for i := range 25 {
		gray := raw[i*size : (i+1)*size]
		var bright int
		for _, px := range gray {
			if px > 100 {
				bright++
			}
		}
		if live := bright > size/3; live != (i >= 10 && i < 15) {
			t.Errorf("decoded frame %d has %d bright pixels", i, bright)
		}
	}
}

func TestCancellationUnblocksPipes(t *testing.T) {
	// A stuck encoder reads no input and emits nothing, blocking both ends.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rosetta-media"), []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	data := make([]byte, 1<<20)
	n, err := startNative(ctx, small, "software", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = n.exchange(feedJPEG, data)
	n.close()
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
		t.Fatalf("shutdown after %v: %v", time.Since(started), err)
	}
}

func TestMissingEncoder(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := startNative(t.Context(), small, "software", "")
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestDefaultStartupAndStop(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	start := time.Now()
	err := NewPipeline(Config{}, Acceleration{}, nil).Run(ctx, func(au [][]byte, pts int64) error {
		t.Logf("first access unit after %s", time.Since(start))
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFitSize(t *testing.T) {
	for _, tc := range [][4]int{
		{3840, 2160, 3840, 2160}, {4096, 2304, 3840, 2160}, {2160, 3840, 2160, 3840},
		{2304, 4096, 2160, 3840}, {4096, 2048, 3840, 1920}, {2500, 2500, 2160, 2160},
		{321, 241, 320, 240}, {12, 12, 16, 16},
	} {
		if w, h := FitSize(tc[0], tc[1]); w != tc[2] || h != tc[3] {
			t.Errorf("size %dx%d became %dx%d, want %dx%d", tc[0], tc[1], w, h, tc[2], tc[3])
		}
	}
}
