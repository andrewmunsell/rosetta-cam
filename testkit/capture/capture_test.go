package capture_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/capture"
)

// Only Next is implemented. Any attempt to wake the camera would panic.
type feed struct {
	rc.RecorderPort
	updates []rc.Update
	end     error
}

func (p *feed) Next(ctx context.Context) (rc.Update, error) {
	if err := ctx.Err(); err != nil {
		return rc.Update{}, err
	}
	if len(p.updates) == 0 {
		return rc.Update{}, p.end
	}
	u := p.updates[0]
	p.updates = p.updates[1:]
	return u, nil
}

func TestCapture(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "demo")
	r, err := capture.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	updates := []rc.Update{
		{Camera: "yard", Sequence: 2, State: rc.Sleeping},
		{Camera: "door", Sequence: 1, State: rc.Live, Motion: true},
		{Camera: "yard", Sequence: 5, State: rc.Unavailable, Motion: true, Fault: "offline"},
	}
	for i := range updates {
		var frame bytes.Buffer
		if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 16+i, 16)), nil); err != nil {
			t.Fatal(err)
		}
		updates[i].Frame.JPEG = frame.Bytes()
		updates[i].At = time.Unix(int64(i), 0).UTC()
	}
	if err := r.Run(t.Context(), &feed{updates: updates, end: rc.ErrClosed}); err != nil {
		t.Fatal(err)
	}
	for camera, indices := range map[string][]int{"yard": {0, 2}, "door": {1}} {
		video, err := os.ReadFile(filepath.Join(dir, camera+".mjpeg"))
		if err != nil {
			t.Fatal(err)
		}
		log, err := os.ReadFile(filepath.Join(dir, camera+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		lines := bytes.Split(bytes.TrimSpace(log), []byte("\n"))
		if len(lines) != len(indices) {
			t.Fatalf("%s: got %d timeline rows, want %d", camera, len(lines), len(indices))
		}
		var offset int64
		for i, idx := range indices {
			u := updates[idx]
			var got capture.Entry
			if err := json.Unmarshal(lines[i], &got); err != nil {
				t.Fatal(err)
			}
			want := capture.Entry{
				Camera: camera, Frame: uint64(i + 1), Offset: offset, Size: len(u.Frame.JPEG),
				Sequence: u.Sequence, At: u.At, State: u.State, Motion: u.Motion, Fault: u.Fault,
			}
			if got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			offset += int64(want.Size)
			if !bytes.Equal(video[want.Offset:offset], u.Frame.JPEG) {
				t.Errorf("mismatched JPEG for %s frame %d", camera, i+1)
			}
		}
		if int64(len(video)) != offset {
			t.Errorf("%s: unexpected video size", camera)
		}
	}
}

func TestCaptureErrors(t *testing.T) {
	dir := t.TempDir()
	r, err := capture.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(id string) error {
		return r.Run(t.Context(), &feed{updates: []rc.Update{{Camera: id}}, end: rc.ErrClosed})
	}
	if err := run("../bad"); err == nil {
		t.Fatal("accepted path escape")
	}
	if err := r.Run(t.Context(), &feed{end: rc.ErrOverflow}); !errors.Is(err, rc.ErrOverflow) {
		t.Fatalf("lost upstream error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Run(ctx, &feed{}); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".jsonl", ".mjpeg"} {
		path := filepath.Join(dir, "yard"+ext)
		if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run("yard"); !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected collision error, got %v", err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "existing" {
			t.Fatalf("overwrote %s: %q, %v", path, b, err)
		}
		if ext == ".jsonl" {
			if _, err := os.Stat(filepath.Join(dir, "yard.mjpeg")); !os.IsNotExist(err) {
				t.Fatalf("partial output left behind: %v", err)
			}
		}
	}
}
