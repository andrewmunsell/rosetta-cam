package rosettacam

import (
	"context"
	"time"
)

// A queue reserves room for alarm and state edges. Repeated video can be
// dropped for a slow client. No adapter can block another's frame clock.
type port struct {
	p           *Proxy
	id          string
	allowDemand bool
	selfClocked bool
	background  BackgroundRenderer
	cameras     map[string]*track
	tracks      map[*track]bool
	queue       chan Update
	closed      chan struct{}
	terminal    error
}

func newPort(p *Proxy, id string, r Recorder) *port {
	a := &port{p: p, id: id, allowDemand: r.AllowDemand, cameras: map[string]*track{}, tracks: map[*track]bool{}, closed: make(chan struct{})}
	a.background, _ = r.Adapter.(BackgroundRenderer)
	if pref, ok := r.Adapter.(StatusPreference); ok {
		a.selfClocked = pref.StatusChangesOnly()
	}
	for _, cam := range r.Cameras {
		c := p.cameras[cam]
		if len(r.Qualities) == 0 {
			a.cameras[cam] = c.primary()
			a.tracks[c.primary()] = true
			continue
		}
		a.cameras[cam] = c.tracks[r.Qualities[0]]
		for _, q := range r.Qualities {
			a.tracks[c.tracks[q]] = true
		}
	}
	if a.selfClocked {
		for t := range a.tracks {
			t.selfClocked++
		}
	}
	// Reserve capacity for simultaneous state changes on every input.
	a.queue = make(chan Update, 8+10*len(a.tracks))
	return a
}

func (a *port) Next(ctx context.Context) (Update, error) {
	if err := ctx.Err(); err != nil {
		return Update{}, err
	}
	if a.p.ctx.Err() != nil {
		return Update{}, ErrClosed
	}
	select {
	case <-a.closed:
		return Update{}, a.terminal
	default:
	}
	select {
	case <-ctx.Done():
		return Update{}, ctx.Err()
	case <-a.p.ctx.Done():
		return Update{}, ErrClosed
	case <-a.closed:
		return Update{}, a.terminal
	case u := <-a.queue:
		return clone(u), nil
	}
}

func (a *port) Snapshot(camera string) (Update, error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if a.terminal != nil {
		return Update{}, a.terminal
	}
	if a.cameras[camera] == nil {
		return Update{}, ErrDenied
	}
	if a.p.ctx.Err() != nil {
		return Update{}, ErrClosed
	}
	return clone(a.cameras[camera].latest), nil
}

func (a *port) Request(d Demand) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if a.terminal != nil {
		return a.terminal
	}
	if !a.allowDemand || a.cameras[d.Camera] == nil {
		return ErrDenied
	}
	return a.p.request(a.id, d)
}

// detach is called under the proxy lock.
func (p *Proxy) detach(a *port) {
	if p.ports[a.id] != a {
		return
	}
	delete(p.ports, a.id)
	if a.terminal == nil {
		a.terminal = ErrClosed
	}
	close(a.closed)
	if a.selfClocked {
		for t := range a.tracks {
			t.selfClocked--
		}
	}
	for id := range a.cameras {
		c := p.cameras[id]
		for k := range c.leases {
			if k.recorder == a.id {
				delete(c.leases, k)
			}
		}
		// Release the hub when there is nobody left to receive this camera.
		c.detached = true
		for _, other := range p.ports {
			if other.cameras[id] != nil {
				c.detached = false
				break
			}
		}
		if c.detached && c.snapshots.cancel != nil {
			c.snapshots.cancel()
		}
	}
}

type updateTrigger uint8

const (
	statusCheck updateTrigger = iota
	policyTick
	frameArrival
)

func (p *Proxy) publish(c *source, t *track, state State, fault string, now time.Time, trigger updateTrigger) {
	u := t.latest
	alarm := now.Before(c.alarmUntil)
	edge := u.State != state || u.Motion != alarm || u.Fault != fault
	if t.size.X != u.SourceWidth || t.size.Y != u.SourceHeight {
		u.SourceWidth, u.SourceHeight = t.size.X, t.size.Y
		edge = true
	}
	if t.rate != nil && t.rate.fps != u.SourceFPS {
		u.SourceFPS = t.rate.fps
		edge = true
	}
	// Every recorder gets state changes and compressed packets. Only
	// independent JPEGs can be sampled on a recorder-specific clock.
	newPacket := t.frame.Video != u.Frame.Video
	sample := !edge && !newPacket
	if sample && (trigger == statusCheck || t.frame.Video != nil) {
		return
	}
	c.sequence++
	u.Sequence = c.sequence
	u.At, u.State, u.Motion, u.Fault = now, state, alarm, fault
	if state == Live {
		u.Frame = t.frame
	} else {
		u.Frame = slates()[state]
	}
	t.latest = u
	for _, a := range p.ports {
		if !a.tracks[t] || sample && a.selfClocked != (trigger == frameArrival) {
			continue
		}
		if !edge && len(a.queue) >= cap(a.queue)-8*len(a.tracks) {
			continue
		}
		select {
		case a.queue <- u:
		default:
			a.terminal = ErrOverflow
			p.detach(a)
		}
	}
}
