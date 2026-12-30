package rosettacam

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"rosettacam/internal/picture"
)

// Proxy owns all stream lifetimes. Its methods are safe for concurrent use.
// Adapter calls and recorder I/O never run under the state lock.
type Proxy struct {
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	policy   Policy
	ids      []string
	cameras  map[string]*source
	ports    map[string]*port
	failures []error
}

var slates = sync.OnceValue(func() map[State]Frame {
	return map[State]Frame{
		Sleeping:    {JPEG: picture.Slate("Camera sleeping")},
		Waking:      {JPEG: picture.Slate("Waking camera")},
		Unavailable: {JPEG: picture.Slate("Unavailable")},
		Live:        {JPEG: picture.Slate("Live video")},
	}
})

// Open starts passive watchers and recorders. Cancel ctx or call Close to stop.
// The initial sleeping snapshot is available before Open returns.
func Open(ctx context.Context, cfg Config) (*Proxy, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	policy := cfg.Policy
	if err := policy.defaults(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &Proxy{ctx: ctx, cancel: cancel, policy: policy, cameras: make(map[string]*source), ports: make(map[string]*port)}
	started := time.Now()
	for id, c := range cfg.Cameras {
		p.ids = append(p.ids, id)
		caps := c.Adapter.Capabilities()
		src := &source{Camera: c, remote: caps.RemoteWake, leases: make(map[session]time.Time), tracks: make(map[string]*track)}
		if len(c.SnapshotSchedule) > 0 {
			src.snapshots, _ = parseSchedule(c.SnapshotSchedule) // checked by Validate
			src.snapshots.advance(started)
		}
		p.cameras[id] = src
	}
	slices.Sort(p.ids)
	// Build the union once. A passive monitor follows the first requested
	// quality in deterministic recorder order without adding another input.
	for _, id := range slices.Sorted(maps.Keys(cfg.Recorders)) {
		r := cfg.Recorders[id]
		for _, q := range r.Qualities {
			cam := r.Cameras[0]
			p.cameras[cam].addTrack(cam, q)
		}
	}
	for id, c := range p.cameras {
		if len(c.qualities) == 0 {
			c.addTrack(id, DefaultQuality)
		}
	}
	for id, r := range cfg.Recorders {
		a := newPort(p, id, r)
		p.ports[id] = a
		if auto, ok := r.Adapter.(AutoFrameRate); ok {
			for t := range a.tracks {
				if auto.MeasureFrameRate(t.latest.Camera, t.latest.Quality) {
					t.rate = new(rateMeter)
				}
			}
		}
	}
	p.reconcile(time.Now(), true)
	ports := maps.Clone(p.ports)
	for _, c := range p.cameras {
		p.wg.Go(func() { p.watch(c) })
	}
	for id, r := range cfg.Recorders {
		conn := ports[id]
		p.wg.Go(func() {
			err := r.Adapter.Run(ctx, conn)
			p.mu.Lock()
			defer p.mu.Unlock()
			if err != nil && !(ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrClosed))) {
				p.failures = append(p.failures, fmt.Errorf("recorder %s: %w", conn.id, err))
			}
			p.detach(conn)
			p.reconcile(time.Now(), false)
		})
	}
	p.wg.Go(func() {
		clock := time.NewTicker(policy.Interval)
		defer clock.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-clock.C:
				p.mu.Lock()
				p.reconcile(time.Now(), true)
				p.mu.Unlock()
			}
		}
	})
	return p, nil
}

// Close cancels the proxy, waits for adapter shutdown and reports recorder
// errors, including failures finalizing a recording. It is idempotent.
func (p *Proxy) Close() error {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return errors.Join(p.failures...)
}

// Snapshot reads the primary input's latest frame without requesting video.
// The first explicit quality in recorder ID order is primary, otherwise default.
func (p *Proxy) Snapshot(camera string) (Update, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return Update{}, ErrClosed
	}
	c := p.cameras[camera]
	if c == nil {
		return Update{}, ErrDenied
	}
	return clone(c.primary().latest), nil
}

func clone(u Update) Update {
	u.Frame = cloneFrame(u.Frame)
	return u
}

func cloneFrame(f Frame) Frame {
	f.JPEG = bytes.Clone(f.JPEG)
	if f.Video != nil {
		v := *f.Video
		v.Data = bytes.Clone(v.Data)
		f.Video = &v
	}
	return f
}

// Wake requests a timed manual view. Repeated calls can extend the same lease
// up to the hard session limit. Use Release to end the manual view early.
func (p *Proxy) Wake(camera string, ttl time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.request("", Demand{Camera: camera, Session: "manual", Action: Start, TTL: ttl})
}

// Release removes only the manual view, preserving motion and recorder demand.
func (p *Proxy) Release(camera string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.request("", Demand{Camera: camera, Session: "manual", Action: End})
}

type session struct{ recorder, id string }

const maxSessions = 128

func (p *Proxy) request(owner string, d Demand) error {
	if p.ctx.Err() != nil {
		return ErrClosed
	}
	c := p.cameras[d.Camera]
	if c == nil {
		return ErrDenied
	}
	if !ValidID(d.Session) {
		return ErrInvalid
	}
	now := time.Now()
	// Expire old leases without starting a pull just before an End.
	c.expire(now, p.policy)
	defer p.reconcile(now, false)
	key := session{owner, d.Session}
	switch d.Action {
	case End:
		c.retire(key)
	case Start, Renew:
		if d.TTL <= 0 || d.TTL > p.policy.MaxLive {
			return ErrInvalid
		}
		if !c.remote {
			return ErrUnsupported
		}
		if c.offline || c.blocked != "" {
			return ErrUnavailable
		}
		if now.Before(c.coolUntil) {
			return ErrBusy
		}
		expiry, ok := c.leases[key]
		if !ok && (d.Action == Renew || owner != "" && slices.Contains(c.retired[:], key)) {
			return ErrExpired
		}
		if !ok && len(c.leases) >= maxSessions {
			return ErrBusy
		}
		// A retried Start from a recorder must not silently renew a lease.
		if d.Action == Start && ok && owner != "" {
			return nil
		}
		if until := now.Add(d.TTL); until.After(expiry) {
			c.leases[key] = until
		}
	default:
		return ErrInvalid
	}
	return nil
}
