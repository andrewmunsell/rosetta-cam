package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	"rosettacam/internal/picture"
)

func TestNormalize(t *testing.T) {
	if cfg, err := (Config{}).Normalize(); err != nil || cfg != (Config{1280, 720, 10, 1500}) {
		t.Fatalf("defaults %+v: %v", cfg, err)
	}
	for _, c := range []Config{{Width: 641}, {Height: 271}, {Height: 2162}, {Width: 8}, {FPS: 31}, {FPS: -1}, {BitrateKbps: 5}, {BitrateKbps: 50001}} {
		if _, err := c.Normalize(); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestSplitStream(t *testing.T) {
	// Mix long and short start codes. The final incomplete picture is discarded.
	wire := []byte{0, 0, 0, 1, 9, 0xf0, 0, 0, 1, 0x65, 0, 0, 3, 1, 0xab, 0, 0, 0, 1, 9, 0xf0, 0, 0, 1, 0x41}
	var got [][][]byte
	err := readStream(iotest.OneByteReader(bytes.NewReader(wire)), func(au [][]byte) error { got = append(got, au); return nil })
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != 1 || len(got[0]) != 2 || !bytes.Equal(got[0][1], []byte{0x65, 0, 0, 3, 1, 0xab}) {
		t.Fatalf("access units %x: %v", got, err)
	}
}

func TestClockedH264(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264")
	}
	cfg := Config{Width: 640, Height: 360, FPS: 20, BitrateKbps: 1500}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	frames := [][]byte{picture.Slate("Camera sleeping"), picture.Slate("Waking camera"), picture.Live("yard", 1), picture.Slate("Unavailable"), picture.Slate("Camera sleeping")}
	i := 0
	next := func() []byte {
		f := frames[min(i/5, len(frames)-1)]
		i++
		return f
	}
	var wire bytes.Buffer
	done := errors.New("received expected frames")
	count := 0
	err := Run(ctx, cfg, next, func(au [][]byte, pts int64) error {
		if pts != int64(count*90000/cfg.FPS) {
			return fmt.Errorf("frame %d: timestamp %d", count, pts)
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
			return fmt.Errorf("frame %d: bad random access point (SPS=%t PPS=%t IDR=%t)", count, sps, pps, idr)
		}
		count++
		if count == 25 {
			return done
		}
		return nil
	})
	if !errors.Is(err, done) {
		t.Fatalf("encode after %d frames: %v", count, err)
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
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	data := make([]byte, 1<<20)
	err := Run(ctx, Config{}, func() []byte { return data }, func([][]byte, int64) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
		t.Fatalf("shutdown after %v: %v", time.Since(started), err)
	}
}

func TestMissingEncoder(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	err := Run(t.Context(), Config{}, nil, nil)
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestDefaultStartupAndStop(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	slate := picture.Slate("Camera sleeping")
	start := time.Now()
	err := Run(ctx, Config{}, func() []byte { return slate }, func(au [][]byte, pts int64) error {
		t.Logf("first access unit after %s", time.Since(start))
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
