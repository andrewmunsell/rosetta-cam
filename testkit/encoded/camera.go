package encoded

import (
	"context"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// Camera advertises a stream only after Play. Replacing a clip while live
// starts the new clip at its IDR without interrupting the adapter session.
type Camera struct {
	events *sim.Camera

	mu       sync.Mutex
	clip     []rc.VideoPacket
	revision uint64
	offline  bool
	drop     chan struct{}
}

func NewCamera(name string) *Camera {
	return &Camera{events: sim.NewCamera(name, sim.CameraConfig{SelfWakeOnly: true})}
}

func (c *Camera) Watch(ctx context.Context, emit func(rc.Event)) error {
	return c.events.Watch(ctx, emit)
}

func (c *Camera) Capabilities() rc.Capabilities { return rc.Capabilities{} }
func (c *Camera) Motion(active bool) error      { return c.events.Motion(active) }
func (c *Camera) Offline(active bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.events.Offline(active); err != nil {
		return err
	}
	c.offline = active
	if active {
		c.clip = nil
	}
	return nil
}

func (c *Camera) Sleep() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.events.Available(false); err != nil {
		return err
	}
	c.clip = nil
	return nil
}

// Play loops one second of packets from Generate until replaced or stopped.
// The caller must keep the packets and their bytes immutable.
func (c *Camera) Play(clip []rc.VideoPacket) error {
	if len(clip) == 0 || len(clip) > 60 || !clip[0].Keyframe {
		return rc.ErrInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.offline {
		return rc.ErrUnavailable
	}
	if err := c.events.Available(true); err != nil {
		return err
	}
	c.clip = clip
	c.revision++
	return nil
}

// Drop simulates a broken transport. The camera remains available, so a proxy
// retry will get a fresh stream starting at the beginning of the clip.
func (c *Camera) Drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drop != nil {
		close(c.drop)
		c.drop = nil
	}
}

func (c *Camera) Stream(ctx context.Context, mode rc.OpenMode, emit func(rc.Frame)) error {
	if mode != rc.AttachOnly {
		return rc.ErrUnsupported
	}
	c.mu.Lock()
	if len(c.clip) == 0 || c.drop != nil {
		c.mu.Unlock()
		return rc.ErrUnavailable
	}
	drop := make(chan struct{})
	c.drop = drop
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.drop == drop {
			c.drop = nil
		}
		c.mu.Unlock()
	}()

	timer := time.NewTimer(0)
	defer timer.Stop()
	var revision uint64
	var index int
	var ts time.Duration
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-drop:
			return rc.ErrUnavailable
		case <-timer.C:
			c.mu.Lock()
			if len(c.clip) == 0 {
				c.mu.Unlock()
				// Let Watch deliver the state edge before the core cancels the stream.
				timer.Reset(10 * time.Millisecond)
				continue
			}
			if revision != c.revision {
				index, revision = 0, c.revision
			}
			packet := c.clip[index]
			index = (index + 1) % len(c.clip)
			interval := time.Second / time.Duration(len(c.clip))
			c.mu.Unlock()
			packet.DTS, packet.PTS = ts, ts
			ts += interval
			timer.Reset(interval)
			emit(rc.Frame{Video: &packet})
		}
	}
}
