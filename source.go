package rosettacam

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"slices"
	"time"
)

type viewState uint8

const (
	viewIdle viewState = iota
	viewFollowing
	viewSpent // require an end before another start can wake the camera
)

// All fields below are protected by Proxy.mu. cancel stays set until Stream
// actually returns, including during shutdown or hub handoff.
type source struct {
	Camera
	snapshots                       snapshotSchedule
	remote, offline, available      bool
	detached                        bool // lost its last recorder; standalone sources remain enabled
	motionTriggered                 bool
	view                            viewState
	leases                          map[session]time.Time
	qualities                       []string
	tracks                          map[string]*track
	sequence                        uint64
	alarmUntil, motionUntil         time.Time
	coolUntil, retryAt              time.Time
	sessionStart, opened, lastFrame time.Time
	cancel                          context.CancelFunc
	stopping                        bool
	fault                           string
	blocked                         string
	retired                         [maxSessions]session
	retiredCursor                   int
	recent                          [64]string
	cursor                          int
	lastEvent                       [ExternalView + 1]time.Time
}

// One track per requested upstream quality. A camera's tracks share demand,
// a wake budget and a hub slot, but never share decoder reference chains.
type track struct {
	latest        Update
	rate          *rateMeter
	frame         Frame
	lastFrame     time.Time
	videoSequence uint64
	discontinuity bool
}

func (c *source) addTrack(camera, quality string) {
	if c.tracks[quality] == nil {
		c.qualities = append(c.qualities, quality)
		c.tracks[quality] = &track{latest: Update{Camera: camera, Quality: quality}}
	}
}

func (c *source) primary() *track { return c.tracks[c.qualities[0]] }

func (p *Proxy) watch(c *source) {
	for p.ctx.Err() == nil {
		err := c.Adapter.Watch(p.ctx, func(e Event) {
			p.mu.Lock()
			defer p.mu.Unlock()
			now := time.Now()
			if p.ctx.Err() != nil || !c.accept(e, now, p.policy.EventMaxAge) {
				return
			}
			switch e.Kind {
			case Motion:
				if e.Active {
					c.alarmUntil = now.Add(p.policy.AlarmTimeout)
					c.motionUntil = now.Add(p.policy.MotionHold)
				} else {
					c.alarmUntil = time.Time{}
				}
			case Available:
				if c.available && !e.Active {
					// A withdrawn stream must not turn the remaining hold
					// into a new remote wake.
					c.motionUntil = time.Time{}
				}
				c.available = e.Active
				c.motionTriggered = e.MotionTriggered
			case Offline:
				c.offline = e.Active
				if c.offline {
					c.available = false
					c.view = viewIdle
				}
			case ExternalView:
				if !e.Active {
					c.view = viewIdle
				} else if c.remote && !c.offline && c.view == viewIdle {
					c.view = viewFollowing
					if now.Before(c.coolUntil) {
						c.view = viewSpent
					}
				}
			}
			p.reconcile(now, false)
		})
		p.mu.Lock()
		c.offline, c.available, c.view = true, false, viewIdle
		if permanent(err) {
			c.blocked = "watch_denied"
		}
		p.reconcile(time.Now(), false)
		p.mu.Unlock()
		if permanent(err) {
			return
		}
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(p.policy.RetryDelay):
		}
	}
}

func (c *source) accept(e Event, now time.Time, maxAge time.Duration) bool {
	if e.Kind < Motion || e.Kind > ExternalView || len(e.ID) > 128 {
		return false
	}
	if e.At.IsZero() {
		e.At = now
	}
	if e.At.Before(c.lastEvent[e.Kind]) || now.Sub(e.At) > maxAge || e.At.Sub(now) > maxAge {
		return false
	}
	if e.ID != "" {
		if slices.Contains(c.recent[:], e.ID) {
			return false
		}
		c.recent[c.cursor] = e.ID
		c.cursor = (c.cursor + 1) % len(c.recent)
	}
	c.lastEvent[e.Kind] = e.At
	return true
}

func permanent(err error) bool {
	return errors.Is(err, ErrDenied) || errors.Is(err, ErrUnsupported)
}

// Keep a bounded replay window even if End raced ahead of Start.
func (c *source) retire(k session) {
	delete(c.leases, k)
	if k.recorder == "" || slices.Contains(c.retired[:], k) {
		return
	}
	c.retired[c.retiredCursor] = k
	c.retiredCursor = (c.retiredCursor + 1) % len(c.retired)
}

// expire handles deadlines even if the source has stalled or keeps failing.
// The wall-clock budget covers retries so a failing source cannot loop forever.
func (c *source) expire(now time.Time, policy Policy) {
	for k, t := range c.leases {
		if !now.Before(t) {
			c.retire(k)
		}
	}
	if !c.sessionStart.IsZero() && now.Sub(c.sessionStart) >= policy.MaxLive {
		for k := range c.leases {
			c.retire(k)
		}
		c.endAutomaticDemand()
		c.coolUntil = now.Add(policy.Cooldown)
	}
	if !c.wanted(now) {
		c.stop()
		c.sessionStart, c.retryAt = time.Time{}, time.Time{}
		c.fault = ""
		return
	}
	if c.offline {
		c.stop()
		return
	}
	if c.cancel != nil && !c.stopping {
		switch {
		case c.lastFrame.IsZero() && now.Sub(c.opened) >= policy.FirstFrameTimeout:
			c.fail("first_frame_timeout", now, policy)
		case !c.lastFrame.IsZero() && now.Sub(c.lastFrame) >= policy.StallTimeout:
			c.fail("stalled", now, policy)
		}
	}
}

// A repeated viewer count can still include the same external viewer after
// a normal end or a hard stop. Only a fresh viewing session may restart it.
func (c *source) endAutomaticDemand() {
	c.motionUntil = time.Time{}
	c.available = false
	if c.view == viewFollowing {
		c.view = viewSpent
	}
}

func (c *source) wanted(now time.Time) bool {
	if c.detached && len(c.leases) == 0 {
		return false
	}
	automatic := (c.available || c.remote) && c.priority(now)
	viewer := c.remote && (c.view == viewFollowing || len(c.leases) > 0)
	return c.blocked == "" && !now.Before(c.coolUntil) && (automatic || viewer)
}

// Only an explicitly motion-triggered attachment shares the motion deadline.
// Arrival order alone cannot tell us why a camera started a stream.
func (c *source) priority(now time.Time) bool {
	return c.available && !c.motionTriggered || now.Before(c.motionUntil)
}

func (c *source) stop() {
	if c.cancel != nil && !c.stopping {
		c.stopping = true
		c.cancel()
	}
	for _, t := range c.tracks {
		t.frame = Frame{}
		t.lastFrame = time.Time{}
		t.rate.reset()
		t.discontinuity = false
	}
	c.lastFrame = time.Time{}
}

func (c *source) fail(reason string, now time.Time, policy Policy) {
	c.stop()
	c.fault = reason
	c.retryAt = now.Add(policy.RetryDelay)
}

func (c *source) status(t *track, now time.Time, policy Policy) (State, string) {
	switch {
	case c.blocked != "":
		return Unavailable, c.blocked
	case c.offline:
		return Unavailable, "offline"
	case !c.wanted(now):
		return Sleeping, ""
	case c.fault != "":
		return Unavailable, c.fault
	case c.cancel == nil || c.stopping:
		return Waking, "waiting"
	// An individual input can time out without interrupting another
	// quality. Only loss of all tracks triggers the shared retry in expire.
	case t.lastFrame.IsZero():
		if now.Sub(c.opened) >= policy.FirstFrameTimeout {
			return Unavailable, "first_frame_timeout"
		}
		return Waking, ""
	case now.Sub(t.lastFrame) >= policy.StallTimeout:
		t.frame, t.discontinuity = Frame{}, true
		t.rate.reset()
		return Unavailable, "stalled"
	default:
		return Live, ""
	}
}

// reconcile serializes selection, admission and publication across hubs. A
// canceled pull retains its slot until Stream returns. Motion can preempt a
// viewer, but simultaneous motion on the same hub waits for the current hold.
func (p *Proxy) reconcile(now time.Time, tick bool) {
	if p.ctx.Err() != nil {
		return
	}
	busy := make(map[string]*source)
	for _, c := range p.cameras {
		c.expire(now, p.policy)
		if c.snapshots.cancel != nil && (c.offline || c.wanted(now)) {
			c.snapshots.cancel()
		}
		if c.Group != "" && (c.cancel != nil || c.snapshots.cancel != nil) {
			busy[c.Group] = c
		}
	}
	for _, priority := range []bool{true, false} {
		for _, id := range p.ids {
			c := p.cameras[id]
			if c.cancel != nil || c.snapshots.cancel != nil || c.offline || !c.wanted(now) || now.Before(c.retryAt) || c.priority(now) != priority {
				continue
			}
			if c.Group != "" {
				if other := busy[c.Group]; other != nil {
					if other.snapshots.cancel != nil {
						other.snapshots.cancel()
					} else if priority && !other.priority(now) {
						other.stop()
					}
					continue
				}
				busy[c.Group] = c
			}
			p.openStream(c, now)
		}
	}
	for _, id := range p.ids {
		c := p.cameras[id]
		if tick && !c.snapshots.next.IsZero() && !now.Before(c.snapshots.next) {
			p.scheduledSnapshot(id, c, now, busy)
		}
		for _, q := range c.qualities {
			t := c.tracks[q]
			state, fault := c.status(t, now, p.policy)
			p.publish(c, t, state, fault, now, tick)
		}
	}
}

func (p *Proxy) openStream(c *source, now time.Time) {
	mode := AllowWake
	if c.available {
		mode = AttachOnly
	}
	ctx, cancel := context.WithCancel(p.ctx)
	c.cancel, c.stopping, c.opened, c.fault = cancel, false, now, ""
	if c.sessionStart.IsZero() {
		c.sessionStart = now
	}
	p.wg.Go(func() {
		defer cancel()
		emit := func(quality string, frame Frame) {
			t := c.tracks[quality]
			if t == nil || ctx.Err() != nil {
				return
			}
			var valid bool
			if frame.Video != nil {
				v := *frame.Video
				v.Keyframe, valid = inspectVideo(frame.Video)
				frame.Video = &v
				if len(frame.JPEG) == 0 || !validFrame(frame) {
					frame.JPEG = slates()[Live].JPEG
				}
			} else {
				valid = validFrame(frame)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			// Compressed packets can arrive between policy ticks. Enforce
			// expiry before updating lastFrame or exposing the new picture.
			now := time.Now()
			c.expire(now, p.policy)
			if ctx.Err() != nil {
				p.reconcile(now, false)
				return
			}
			v := frame.Video
			if v != nil && !v.Keyframe {
				previous := t.frame.Video
				valid = valid && previous != nil && previous.Codec == v.Codec &&
					!t.discontinuity && now.Sub(t.lastFrame) < p.policy.StallTimeout
			}
			if !valid {
				t.rate.reset()
				if v != nil {
					t.discontinuity = true
				}
				return
			}
			if v != nil {
				if t.discontinuity && t.videoSequence != 0 {
					t.videoSequence++ // signal a broken prediction chain
				}
				t.discontinuity = false
				t.videoSequence++
				v.Sequence = t.videoSequence
			}
			t.frame, t.lastFrame, c.lastFrame = frame, now, now
			if t.rate != nil && t.rate.fps == 0 {
				t.rate.observe(frame, now)
			}
			if t.latest.State != Live {
				p.reconcile(now, false)
			} else if frame.Video != nil || t.latest.Frame.Video != nil {
				// Inter pictures depend on earlier packets, even when the
				// adapter produces them faster than the proxy's JPEG clock.
				p.publish(c, t, Live, "", now, false)
			}
		}
		var err error
		if len(c.qualities) == 1 && c.qualities[0] == DefaultQuality {
			err = c.Adapter.Stream(ctx, mode, func(frame Frame) { emit(DefaultQuality, frame) })
		} else {
			err = c.Adapter.(QualityCameraAdapter).StreamQualities(ctx, mode, slices.Clone(c.qualities), emit)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		now := time.Now()
		if ctx.Err() == nil && err == nil {
			// An independent manual or recorder lease may retry after backoff.
			c.endAutomaticDemand()
			c.stop()
			c.retryAt = now.Add(p.policy.RetryDelay)
		} else if ctx.Err() == nil {
			if permanent(err) {
				c.blocked = "stream_denied"
			}
			c.fail("stream_ended", now, p.policy)
		}
		c.cancel = nil
		p.reconcile(now, false)
	})
}

// Check dimensions before decoding to bound work and reject corrupt images.
func validFrame(f Frame) bool {
	if len(f.JPEG) > 1<<20 {
		return false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(f.JPEG))
	if err != nil || cfg.Width != 480 || cfg.Height != 270 {
		return false
	}
	_, err = jpeg.Decode(bytes.NewReader(f.JPEG))
	return err == nil
}
