// Package sim provides in-memory camera and recorder adapters for exercising
// Rosetta Cam without accounts, network access or physical devices.
package sim

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
)

// CameraConfig configures one camera. The zero value supports remote wake,
// emits the first frame immediately and delivers 10 frames per second.
type CameraConfig struct {
	SelfWakeOnly bool
	Latency      time.Duration
	Interval     time.Duration
	// Clip optionally generates an immutable loop of encoded packets on
	// the first unstalled frame of each session. It must honor cancellation.
	Clip func(context.Context) ([]rc.VideoPacket, error)
	// QualityClips provides additional independently encoded loops. Each
	// selected loop advances one packet per Interval. "default" always
	// refers to Clip, or to the JPEG simulator when Clip is nil.
	QualityClips map[string]func(context.Context) ([]rc.VideoPacket, error)
}

// CameraStats counts successful stream opens and emitted frames. A stalled
// or dropped stream still counts as an open, even if it never sent a frame.
type CameraStats struct {
	Starts, Stops, Wakes, Attaches, Frames int
	Active                                 bool
}

// Camera separates the event feed from video. Motion alone does not make
// an attach-only camera available. Call Available(true) for its physical wake.
type Camera struct {
	name string
	cfg  CameraConfig

	mu        sync.Mutex
	ready     chan struct{}
	events    chan rc.Event
	eventID   uint64
	motion    bool
	available bool
	offline   bool
	stalled   bool
	drop      chan struct{}
	mode      rc.OpenMode
	stats     CameraStats
}

var _ rc.CameraAdapter = (*Camera)(nil)

// NewCamera uses name as the visible identifier in synthetic live frames.
func NewCamera(name string, cfg CameraConfig) *Camera {
	if cfg.Interval <= 0 {
		cfg.Interval = 100 * time.Millisecond
	}
	cfg.QualityClips = maps.Clone(cfg.QualityClips)
	for id, generate := range cfg.QualityClips {
		if id == "default" || !rc.ValidID(id) || generate == nil {
			delete(cfg.QualityClips, id)
		}
	}
	return &Camera{name: name, cfg: cfg, ready: make(chan struct{})}
}

// Qualities lists additional inputs without opening the camera.
func (c *Camera) Qualities() []string {
	return slices.Sorted(maps.Keys(c.cfg.QualityClips))
}

func (c *Camera) Capabilities() rc.Capabilities {
	return rc.Capabilities{RemoteWake: !c.cfg.SelfWakeOnly}
}

// Ready closes when the first event watcher is attached.
func (c *Camera) Ready() <-chan struct{} { return c.ready }

func (c *Camera) Stats() CameraStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

// Watch publishes current state on every connection, then delivers each
// accepted event in order. No watcher is needed to seed the initial state.
func (c *Camera) Watch(ctx context.Context, emit func(rc.Event)) error {
	c.mu.Lock()
	if c.events != nil {
		c.mu.Unlock()
		return rc.ErrBusy
	}
	events := make(chan rc.Event, 64)
	c.events = events
	events <- c.eventLocked(rc.Offline, c.offline)
	if c.motion {
		events <- c.eventLocked(rc.Motion, true)
	}
	if c.available {
		events <- c.eventLocked(rc.Available, true)
	}
	select {
	case <-c.ready:
	default:
		close(c.ready)
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.events = nil
		c.applyDisconnectLocked()
		c.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event := <-events:
			emit(event)
			// Deliver the level change before interrupting the pull. Otherwise
			// Stream can report a spurious fault during an ordinary return to sleep.
			if event.Kind == rc.Available && !event.Active || event.Kind == rc.Offline && event.Active {
				c.mu.Lock()
				c.applyDisconnectLocked()
				c.mu.Unlock()
			}
		}
	}
}

func (c *Camera) eventLocked(kind rc.EventKind, active bool) rc.Event {
	c.eventID++
	return rc.Event{ID: strconv.FormatUint(c.eventID, 10), Kind: kind, Active: active, At: time.Now()}
}

// Motion reports a new alarm edge or pulse. Event setters return ErrBusy
// without changing state if a connected watcher has fallen behind.
func (c *Camera) Motion(active bool) error { return c.set(rc.Motion, active) }

// Available announces or withdraws a stream the camera started itself.
func (c *Camera) Available(active bool) error { return c.set(rc.Available, active) }

// Offline(true) interrupts any current stream and prevents new streams.
func (c *Camera) Offline(active bool) error { return c.set(rc.Offline, active) }

func (c *Camera) set(kind rc.EventKind, active bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events != nil {
		select {
		case c.events <- c.eventLocked(kind, active):
		default:
			return rc.ErrBusy
		}
	}
	switch kind {
	case rc.Motion:
		c.motion = active
	case rc.Available:
		c.available = active
	case rc.Offline:
		c.offline = active
		if active {
			c.available = false
		}
	}
	if c.events == nil {
		c.applyDisconnectLocked()
	}
	return nil
}

func (c *Camera) applyDisconnectLocked() {
	if c.offline || (!c.available && c.mode == rc.AttachOnly) {
		c.dropLocked()
	}
}

// Stall pauses frame delivery without closing the stream or the event feed.
func (c *Camera) Stall(active bool) {
	c.mu.Lock()
	c.stalled = active
	c.mu.Unlock()
}

// Drop interrupts only the current video stream. Future opens can succeed.
func (c *Camera) Drop() {
	c.mu.Lock()
	c.dropLocked()
	c.mu.Unlock()
}

func (c *Camera) dropLocked() {
	if c.drop != nil {
		close(c.drop)
		c.drop = nil
	}
}

func (c *Camera) open(mode rc.OpenMode) (<-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case mode != rc.AllowWake && mode != rc.AttachOnly:
		return nil, rc.ErrInvalid
	case mode == rc.AllowWake && c.cfg.SelfWakeOnly:
		return nil, rc.ErrUnsupported
	case c.offline || (mode == rc.AttachOnly && !c.available):
		return nil, rc.ErrUnavailable
	case c.stats.Active:
		return nil, rc.ErrBusy
	}
	c.drop, c.mode = make(chan struct{}), mode
	c.stats.Active = true
	c.stats.Starts++
	if mode == rc.AllowWake {
		c.stats.Wakes++
	} else {
		c.stats.Attaches++
	}
	return c.drop, nil
}

func (c *Camera) Stream(ctx context.Context, mode rc.OpenMode, emit func(rc.Frame)) error {
	return c.StreamQualities(ctx, mode, []string{"default"}, func(_ string, f rc.Frame) { emit(f) })
}

// CaptureSnapshot exercises the same latency, stalls and cancellation as
// a camera that needs a brief private pull to obtain one picture.
func (c *Camera) CaptureSnapshot(ctx context.Context, samples rc.StreamSamples) (rc.Frame, error) {
	return rc.SnapshotFromStream(ctx, c, samples)
}

type clipLoop struct {
	quality  string
	generate func(context.Context) ([]rc.VideoPacket, error)
	packets  []rc.VideoPacket
	index    int
	pts      time.Duration
}

func (c *Camera) selectClips(qualities []string) ([]clipLoop, error) {
	loops := make([]clipLoop, len(qualities))
	seen := make(map[string]bool, len(qualities))
	for i, id := range qualities {
		if !rc.ValidID(id) || seen[id] {
			return nil, rc.ErrInvalid
		}
		seen[id] = true
		generate := c.cfg.QualityClips[id]
		if id == "default" {
			generate = c.cfg.Clip
		} else if generate == nil {
			return nil, rc.ErrUnsupported
		}
		loops[i] = clipLoop{quality: id, generate: generate}
	}
	return loops, nil
}

func (loop *clipLoop) prepare(ctx context.Context) error {
	if loop.generate == nil {
		return nil
	}
	clip, err := loop.generate(ctx)
	if err != nil {
		return err
	}
	if len(clip) == 0 || !clip[0].Keyframe {
		return rc.ErrInvalid
	}
	loop.packets = clip
	return nil
}

// StreamQualities holds one camera session for all requested inputs. Frames
// arrive serially in selection order, each with its own loop and timestamps.
func (c *Camera) StreamQualities(ctx context.Context, mode rc.OpenMode, qualities []string, emit func(string, rc.Frame)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(qualities) == 0 || emit == nil {
		return rc.ErrInvalid
	}
	loops, err := c.selectClips(qualities)
	if err != nil {
		return err
	}
	drop, err := c.open(mode)
	if err != nil {
		return err
	}
	defer func() {
		c.mu.Lock()
		c.stats.Active = false
		c.stats.Stops++
		c.drop = nil
		c.mu.Unlock()
	}()

	timer := time.NewTimer(c.cfg.Latency)
	defer timer.Stop()
	prepared := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-drop:
			return rc.ErrUnavailable
		case <-timer.C:
		}
		timer.Reset(c.cfg.Interval)
		c.mu.Lock()
		stalled := c.stalled
		seq := c.stats.Frames + 1
		c.mu.Unlock()
		if stalled {
			continue
		}
		if !prepared {
			for i := range loops {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := loops[i].prepare(ctx); err != nil {
					return err
				}
			}
			prepared = true
			timer.Reset(c.cfg.Interval)
		}
		for i := range loops {
			loop := &loops[i]
			var frame rc.Frame
			if loop.packets == nil {
				frame.JPEG = picture.Live(c.name, uint64(seq))
			} else {
				packet := loop.packets[loop.index]
				packet.DTS, packet.PTS = loop.pts, loop.pts
				frame.Video = &packet
			}
			c.mu.Lock()
			if c.stalled || c.drop == nil || ctx.Err() != nil {
				c.mu.Unlock()
				break
			}
			c.stats.Frames++
			c.mu.Unlock()
			if loop.packets != nil {
				loop.index = (loop.index + 1) % len(loop.packets)
				loop.pts += c.cfg.Interval
			}
			emit(loop.quality, frame)
		}
	}
}
