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
	cameras     map[string]bool
	queue       chan Update
	closed      chan struct{}
	terminal    error
}

func newPort(p *Proxy, id string, r Recorder) *port {
	a := &port{p: p, id: id, allowDemand: r.AllowDemand, cameras: map[string]bool{}, queue: make(chan Update, 16+2*len(r.Cameras)), closed: make(chan struct{})}
	for _, cam := range r.Cameras {
		a.cameras[cam] = true
	}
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
	if !a.cameras[camera] {
		return Update{}, ErrDenied
	}
	return a.p.snapshot(camera)
}

func (a *port) Request(d Demand) error {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	if a.terminal != nil {
		return a.terminal
	}
	if !a.allowDemand || !a.cameras[d.Camera] {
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
	for id := range a.cameras {
		c := p.cameras[id]
		for k := range c.leases {
			if k.recorder == a.id {
				delete(c.leases, k)
			}
		}
	}
}

func (p *Proxy) publish(c *source, state State, fault string, now time.Time, tick bool) {
	u := c.latest
	alarm := now.Before(c.alarmUntil)
	edge := u.State != state || u.Motion != alarm || u.Fault != fault
	// Clock JPEGs, publish compressed video once on receipt, and always
	// deliver alarm and state edges, including during a video stall.
	newPacket := c.frame.Video != u.Frame.Video
	jpegTick := tick && c.frame.Video == nil
	if !edge && !newPacket && !jpegTick {
		return
	}
	u.Sequence++
	u.At, u.State, u.Motion, u.Fault = now, state, alarm, fault
	if state == Live {
		u.Frame = c.frame
	} else {
		u.Frame = slates()[state]
	}
	c.latest = u
	for _, a := range p.ports {
		if !a.cameras[u.Camera] {
			continue
		}
		if !edge && len(a.queue) >= cap(a.queue)-8 {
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
