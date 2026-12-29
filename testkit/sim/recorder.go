package sim

import (
	"context"
	"slices"
	"sync"

	rc "rosettacam"
)

// Recorder observes a bounded history per camera. Observing, reading history
// or taking snapshots never requests a live stream. Treat JPEGs as immutable.
type Recorder struct {
	mu           sync.Mutex
	ready        chan struct{}
	port         rc.RecorderPort
	observations chan rc.Update
	limit        int
	cameras      map[string]*recording
}

type recording struct {
	frames  int
	history []rc.Update
	next    int
}

var _ rc.RecorderAdapter = (*Recorder)(nil)

// NewRecorder always retains at least the most recent update per camera.
func NewRecorder(history int) *Recorder {
	return &Recorder{
		ready:   make(chan struct{}),
		limit:   max(1, history),
		cameras: make(map[string]*recording),
	}
}

// Ready closes when the first recorder port is attached.
func (r *Recorder) Ready() <-chan struct{} { return r.ready }

// Observations returns a best-effort stream of subsequent updates for a
// single consumer. When full it skips updates. The channel spans reconnects,
// so consumers should use their own context to stop reading.
func (r *Recorder) Observations() <-chan rc.Update {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.observations == nil {
		r.observations = make(chan rc.Update, 32)
	}
	return r.observations
}

func (r *Recorder) Run(ctx context.Context, port rc.RecorderPort) error {
	r.mu.Lock()
	if r.port != nil {
		r.mu.Unlock()
		return rc.ErrBusy
	}
	r.port = port
	select {
	case <-r.ready:
	default:
		close(r.ready)
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.port = nil
		r.mu.Unlock()
	}()
	for {
		u, err := port.Next(ctx)
		if err != nil {
			return err
		}
		r.record(u)
	}
}

func (r *Recorder) record(u rc.Update) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cameras[u.Camera]
	if c == nil {
		c = &recording{}
		r.cameras[u.Camera] = c
	}
	if len(u.Frame.JPEG) > 0 {
		c.frames++
	}
	if len(c.history) < r.limit {
		c.history = append(c.history, u)
	} else {
		c.history[c.next] = u
	}
	c.next = (c.next + 1) % r.limit
	select {
	case r.observations <- u:
	default:
	}
}

// Latest returns the last update observed on this recorder's connection.
func (r *Recorder) Latest(camera string) (rc.Update, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cameras[camera]
	if c == nil {
		return rc.Update{}, false
	}
	return c.history[(c.next+len(c.history)-1)%len(c.history)], true
}

// History returns retained updates in arrival order, oldest first.
func (r *Recorder) History(camera string) []rc.Update {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cameras[camera]
	if c == nil {
		return nil
	}
	return slices.Concat(c.history[c.next:], c.history[:c.next])
}

// Frames counts frames even after eviction from history.
func (r *Recorder) Frames(camera string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.cameras[camera]; c != nil {
		return c.frames
	}
	return 0
}

// Request simulates a deliberate viewer start, renewal or end. The proxy
// enforces recorder authorization, TTL limits and camera capabilities.
func (r *Recorder) Request(d rc.Demand) error {
	r.mu.Lock()
	port := r.port
	r.mu.Unlock()
	if port == nil {
		return rc.ErrClosed
	}
	return port.Request(d)
}

// Snapshot requests the proxy's current frame without waiting for another update.
func (r *Recorder) Snapshot(camera string) (rc.Update, error) {
	r.mu.Lock()
	port := r.port
	r.mu.Unlock()
	if port == nil {
		return rc.Update{}, rc.ErrClosed
	}
	return port.Snapshot(camera)
}
