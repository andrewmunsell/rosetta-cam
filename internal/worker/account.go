// Package worker supervises camera adapters. One child owns the
// account session for all its assigned cameras. No media or credentials cross
// the control socket.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	rc "rosettacam"
	"rosettacam/internal/worker/wire"
)

const Version = 1

// Account starts on the first Watch and shuts down after the last one returns.
type Account struct {
	// TraceOutput optionally supplies a fresh adapter-owned diagnostic
	// filter for each child. Set it before Watch. Never forward raw output.
	TraceOutput func() io.Writer

	program string
	args    []string
	init    *wire.Init
	timeout time.Duration
	backoff time.Duration

	// Serialize watcher registration with waiting for the last child to exit.
	// The child reader never takes life or holds mu while invoking a callback.
	life   sync.Mutex
	refs   int
	cancel context.CancelFunc
	done   chan struct{}

	mu           sync.Mutex
	devices      map[string]*device
	capabilities map[string]rc.Capabilities
	follow       map[string]bool
	media        *mediaLink
	nextSession  uint64
	denied       bool
	seq          uint64
}

type device struct {
	online          bool
	available       bool
	motionTriggered bool
	pulse           rc.Event
	view            rc.Event
	sub             *subscription
}

type subscription struct {
	events chan rc.Event
	failed chan error
}

// New takes an executable and fixed arguments selected by the host, never by
// adapter configuration. Construction and capability checks perform no I/O.
func New(program string, args []string, init *wire.Init) *Account {
	opts := proto.CloneOf(init)
	opts.Version = Version
	a := &Account{
		program: program, args: slices.Clone(args), init: opts,
		timeout: 35 * time.Second, backoff: time.Second,
		devices: make(map[string]*device),
	}
	for _, alias := range opts.Devices {
		a.devices[alias] = &device{}
	}
	return a
}

type camera struct {
	account *Account
	alias   string
}

func (a *Account) Camera(alias string) rc.CameraAdapter { return camera{a, alias} }

func (c camera) Capabilities() rc.Capabilities { return c.account.capabilities[c.alias] }

func (c camera) Watch(ctx context.Context, emit func(rc.Event)) error {
	sub, err := c.account.subscribe(ctx, c.alias)
	if err != nil {
		return err
	}
	defer c.account.unsubscribe(c.alias)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-sub.failed:
			return err
		case event := <-sub.events:
			emit(event)
		}
	}
}

func (a *Account) subscribe(ctx context.Context, alias string) (*subscription, error) {
	a.life.Lock()
	defer a.life.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.devices[alias]
	if d == nil || a.denied {
		return nil, rc.ErrDenied
	}
	if d.sub != nil {
		return nil, rc.ErrBusy
	}
	d.sub = &subscription{events: make(chan rc.Event, 64), failed: make(chan error, 1)}
	d.sub.events <- a.health(d)
	if d.available {
		d.sub.events <- a.availability(d)
	}
	if d.pulse.ID != "" {
		// A sibling can start the worker before this Watch is registered.
		// Preserve receipt time and ID so core expiry/deduplication still work.
		d.sub.events <- d.pulse
	}
	if d.view.Active {
		d.sub.events <- d.view
	}
	if a.refs == 0 {
		runCtx, cancel := context.WithCancel(context.Background())
		a.cancel, a.done = cancel, make(chan struct{})
		go a.supervise(runCtx)
	}
	a.refs++
	return d.sub, nil
}

func (a *Account) unsubscribe(alias string) {
	a.life.Lock()
	defer a.life.Unlock()
	a.mu.Lock()
	a.devices[alias].sub = nil
	a.mu.Unlock()
	a.refs--
	if a.refs == 0 {
		a.cancel()
		<-a.done
		for _, d := range a.devices {
			*d = device{}
		}
	}
}

// Isolate a stalled subscriber. Its Watch will reconnect through the core,
// leaving the session and all other cameras on this account untouched.
func (d *device) deliver(e rc.Event) {
	if d.sub != nil {
		select {
		case d.sub.events <- e:
		default:
			d.fail(rc.ErrOverflow)
		}
	}
}

func (d *device) fail(err error) {
	if d.sub != nil {
		select {
		case d.sub.failed <- err:
		default:
		}
	}
}

func (a *Account) health(d *device) rc.Event {
	a.seq++
	return rc.Event{ID: fmt.Sprintf("health-%d", a.seq), Kind: rc.Offline, Active: !d.online}
}

func (a *Account) availability(d *device) rc.Event {
	a.seq++
	return rc.Event{ID: fmt.Sprintf("available-%d", a.seq), Kind: rc.Available, Active: d.available, MotionTriggered: d.motionTriggered}
}

// Only host-defined messages may reach logs. A worker can send arbitrary
// data in an event ID, including private vendor errors.
type denial struct{ reason string }

func (d denial) Error() string { return d.reason }
func (d denial) Unwrap() error { return rc.ErrDenied }

func deniedAccess(code string) error {
	switch code {
	case "credentials_invalid":
		return denial{"check the credentials file, format and mount permissions"}
	case "credentials_devices":
		return denial{"check device aliases and camera IDs against the account inventory"}
	case "credentials_challenge":
		return denial{"interactive verification required, pair the account"}
	case "credentials_rejected":
		return denial{"account login failed, check credentials and account settings"}
	default:
		return rc.ErrDenied
	}
}

func (a *Account) dispatch(msg *wire.Event) error {
	if msg.Version != Version || msg.MotionTriggered && msg.Kind != wire.Kind_AVAILABLE {
		return rc.ErrInvalid
	}
	if msg.Device == "" {
		switch msg.Kind {
		case wire.Kind_HEARTBEAT:
			return nil
		case wire.Kind_DENIED:
			return deniedAccess(msg.Id)
		case wire.Kind_RETRY:
			return rc.ErrUnavailable
		default:
			return rc.ErrInvalid
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.devices[msg.Device]
	if d == nil {
		return rc.ErrInvalid
	}
	switch msg.Kind {
	case wire.Kind_ONLINE, wire.Kind_OFFLINE:
		d.online = msg.Kind == wire.Kind_ONLINE
		if !d.online {
			d.available = false
			d.view = rc.Event{}
		}
		d.deliver(a.health(d))
	case wire.Kind_AVAILABLE, wire.Kind_UNAVAILABLE:
		if _, ok := a.capabilities[msg.Device]; !ok || !d.online {
			return rc.ErrInvalid
		}
		d.available = msg.Kind == wire.Kind_AVAILABLE
		d.motionTriggered = msg.MotionTriggered
		d.deliver(a.availability(d))
	case wire.Kind_VIEW_START, wire.Kind_VIEW_END:
		if !a.follow[msg.Device] || !a.capabilities[msg.Device].RemoteWake || !d.online {
			return rc.ErrInvalid
		}
		active := msg.Kind == wire.Kind_VIEW_START
		if d.view.Active == active {
			return nil
		}
		a.seq++
		d.view = rc.Event{ID: fmt.Sprintf("view-%d", a.seq), Kind: rc.ExternalView, Active: active, At: time.Now()}
		d.deliver(d.view)
	case wire.Kind_MOTION:
		// Keep vendor IDs distinct from locally generated IDs.
		if len(msg.Id) > 126 {
			return rc.ErrInvalid
		}
		id := "m:" + msg.Id
		if msg.Id == "" {
			a.seq++
			id = fmt.Sprintf("pulse-%d", a.seq)
		}
		at := time.Now()
		if msg.AtMs != 0 {
			at = time.UnixMilli(msg.AtMs)
		}
		d.pulse = rc.Event{ID: id, Kind: rc.Motion, Active: true, At: at}
		d.deliver(d.pulse)
	default:
		return rc.ErrInvalid
	}
	return nil
}

func (a *Account) disconnected(denied bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.denied = denied
	for _, d := range a.devices {
		d.online, d.available = false, false
		d.view = rc.Event{}
		if denied {
			d.fail(rc.ErrDenied)
		} else {
			d.deliver(a.health(d))
		}
	}
}

func (a *Account) supervise(ctx context.Context) {
	defer close(a.done)
	delay := a.backoff
	for ctx.Err() == nil {
		started := time.Now()
		err := a.run(ctx)
		if ctx.Err() != nil {
			return
		}
		denied := errors.Is(err, rc.ErrDenied)
		a.disconnected(denied)
		// Never forward child output, raw messages or OS errors with paths.
		if denied {
			reason := "check pairing"
			var d denial
			if errors.As(err, &d) {
				reason = d.reason
			}
			log.Printf("camera worker %q denied access, %s and restart", a.init.Account, reason)
			return
		}
		if time.Since(started) >= time.Minute {
			delay = a.backoff
		}
		log.Printf("camera worker %q disconnected, retrying in %s", a.init.Account, delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, time.Minute)
		}
	}
}
