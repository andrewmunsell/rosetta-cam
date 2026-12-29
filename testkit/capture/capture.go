// Package capture records a bounded simulator run as raw Motion JPEG and a
// matching JSONL timeline per camera. It never requests a wake. For example,
// ffplay -f mjpeg -framerate 10 yard.mjpeg plays the frames at a fixed rate.
// Use the timeline timestamps for exact timing, including state transitions.
package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	rc "rosettacam"
)

// Recorder saves one JPEG per update, including sleeping and fault slates.
// Files grow until the run ends. Use a fresh directory for each scenario.
type Recorder struct {
	dir string
}

var _ rc.RecorderAdapter = (*Recorder)(nil)

// New creates the output directory if needed. Run refuses to overwrite files.
func New(dir string) (*Recorder, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Recorder{dir: dir}, nil
}

// Entry describes one frame in the corresponding <camera>.mjpeg file.
// Frame is one-based. Offset is the zero-based byte position.
type Entry struct {
	Camera   string    `json:"camera"`
	Frame    uint64    `json:"frame"`
	Offset   int64     `json:"offset"`
	Size     int       `json:"size"`
	Sequence uint64    `json:"sequence"`
	At       time.Time `json:"at"`
	State    rc.State  `json:"state"`
	Motion   bool      `json:"motion"`
	Fault    string    `json:"fault,omitempty"`
}

type track struct {
	video, timeline *os.File
	encoder         *json.Encoder
	frame           uint64
	offset          int64
}

func openTrack(root *os.Root, camera string) (*track, error) {
	if !rc.ValidID(camera) {
		return nil, fmt.Errorf("invalid camera ID %q", camera)
	}
	const flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	video, err := root.OpenFile(camera+".mjpeg", flags, 0600)
	if err != nil {
		return nil, err
	}
	timeline, err := root.OpenFile(camera+".jsonl", flags, 0600)
	if err != nil {
		return nil, errors.Join(err, video.Close(), root.Remove(camera+".mjpeg"))
	}
	return &track{video: video, timeline: timeline, encoder: json.NewEncoder(timeline)}, nil
}

func (t *track) write(u rc.Update) error {
	n, err := t.video.Write(u.Frame.JPEG)
	if err != nil {
		return err
	}
	t.frame++
	entry := Entry{
		Camera: u.Camera, Frame: t.frame, Offset: t.offset, Size: n,
		Sequence: u.Sequence, At: u.At, State: u.State, Motion: u.Motion, Fault: u.Fault,
	}
	t.offset += int64(n)
	return t.encoder.Encode(entry)
}

// Run consumes updates until the port closes or the context is canceled.
func (r *Recorder) Run(ctx context.Context, port rc.RecorderPort) (err error) {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return err
	}
	tracks := make(map[string]*track)
	defer func() {
		for _, t := range tracks {
			err = errors.Join(err, t.video.Close(), t.timeline.Close())
		}
		err = errors.Join(err, root.Close())
	}()

	for {
		u, err := port.Next(ctx)
		if err != nil {
			if errors.Is(err, rc.ErrClosed) || errors.Is(err, ctx.Err()) {
				return nil
			}
			return err
		}
		t := tracks[u.Camera]
		if t == nil {
			t, err = openTrack(root, u.Camera)
			if err != nil {
				return err
			}
			tracks[u.Camera] = t
		}
		if err := t.write(u); err != nil {
			return fmt.Errorf("capture %s: %w", u.Camera, err)
		}
	}
}
