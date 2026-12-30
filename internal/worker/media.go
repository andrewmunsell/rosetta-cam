package worker

import (
	"bufio"
	"context"
	"io"
	"maps"
	"net"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/internal/worker/wire"
)

// NewStreaming opts specific assigned aliases into media transport. Event-only
// workers never inherit this socket or receive wake commands.
func NewStreaming(program string, args []string, init *wire.Init, capabilities map[string]rc.Capabilities, externalView ...string) *Account {
	a := New(program, args, init)
	a.capabilities = maps.Clone(capabilities)
	for alias := range a.capabilities {
		if a.devices[alias] == nil {
			delete(a.capabilities, alias)
		}
	}
	// Only the host binding can grant external-view permission. Settings
	// belong to the worker and are opaque to the supervisor.
	a.follow = make(map[string]bool, len(externalView))
	for _, alias := range externalView {
		if a.capabilities[alias].RemoteWake {
			a.follow[alias] = true
		}
	}
	return a
}

type pull struct {
	alias   string
	packets chan *rc.VideoPacket
	failed  chan error
}

type mediaLink struct {
	net.Conn
	write   sync.Mutex
	streams map[uint64]*pull // guarded by Account.mu
}

func (l *mediaLink) command(ctx context.Context, alias string, id uint64, op wire.Media_Op) error {
	l.write.Lock()
	defer l.write.Unlock()
	// A wake can expire while another camera owns the shared writer.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	err := writeMessage(l, &wire.Media{Version: Version, Device: alias, Session: id, Op: op})
	if err != nil {
		l.Close()
	}
	return err
}

func (a *Account) attachMedia(l *mediaLink, control net.Conn) func() {
	a.mu.Lock()
	a.media = l
	a.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer control.Close()
		defer l.Close()
		r := bufio.NewReader(l)
		for {
			// Idle links need no heartbeat here. Bound partial headers/payloads.
			if _, err := r.Peek(1); err != nil {
				return
			}
			l.SetReadDeadline(time.Now().Add(5 * time.Second))
			if a.receivePacket(l, r) != nil {
				return
			}
			l.SetReadDeadline(time.Time{})
		}
	}()
	return func() {
		l.Close()
		<-done
		a.mu.Lock()
		a.media = nil
		for id := range l.streams {
			l.end(id, rc.ErrUnavailable)
		}
		a.mu.Unlock()
	}
}

// end closes just the affected pull. Late packets from a prior session
// cannot be delivered to another camera or to a replacement session.
func (l *mediaLink) end(id uint64, err error) {
	if p := l.streams[id]; p != nil {
		delete(l.streams, id)
		if err == nil {
			// Deliver the last pictures before a clean end. A failure
			// can interrupt the consumer immediately.
			close(p.packets)
		} else {
			p.failed <- err
		}
	}
}

func (a *Account) receivePacket(l *mediaLink, r io.Reader) error {
	var h wire.Media
	if err := readMessage(r, &h); err != nil {
		return err
	}
	if h.Version != Version || h.Session == 0 || h.Size > rc.MaxVideoPacketSize {
		return rc.ErrInvalid
	}
	if h.Op == wire.Media_END && h.Size == 0 {
		a.mu.Lock()
		defer a.mu.Unlock()
		if p := l.streams[h.Session]; p != nil && h.Device != p.alias {
			return rc.ErrInvalid
		}
		if h.Completed {
			l.end(h.Session, nil)
		} else {
			l.end(h.Session, rc.ErrUnavailable)
		}
		return nil
	}
	if h.Completed || h.Size == 0 || (h.Op != wire.Media_H264 && h.Op != wire.Media_HEVC) {
		return rc.ErrInvalid
	}
	packet := &rc.VideoPacket{Codec: rc.CodecH264, Data: make([]byte, h.Size), PTS: time.Duration(h.PtsNs), DTS: time.Duration(h.DtsNs)}
	if h.Op == wire.Media_HEVC {
		packet.Codec = rc.CodecH265
	}
	if _, err := io.ReadFull(r, packet.Data); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := l.streams[h.Session]
	if p == nil {
		return nil
	}
	if p.alias != h.Device {
		return rc.ErrInvalid
	}
	select {
	case p.packets <- packet:
	default:
		l.end(h.Session, rc.ErrOverflow)
	}
	return nil
}

// An empty capability entry supports passive attachment. An entry granted
// only for private snapshots must never enable live attachment.
func (a *Account) canAttach(alias string) bool {
	caps, ok := a.capabilities[alias]
	return ok && (caps.RemoteWake || !caps.SnapshotWake)
}

func (c camera) Stream(ctx context.Context, mode rc.OpenMode, emit func(rc.Frame)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a := c.account
	caps := a.capabilities[c.alias]
	op := wire.Media_WAKE
	switch mode {
	case rc.SnapshotOnly:
		if !caps.SnapshotWake {
			return rc.ErrUnsupported
		}
	case rc.AllowWake:
		if !caps.RemoteWake {
			return rc.ErrUnsupported
		}
	case rc.AttachOnly:
		if !a.canAttach(c.alias) {
			return rc.ErrUnsupported
		}
		op = wire.Media_ATTACH
	default:
		return rc.ErrInvalid
	}
	a.mu.Lock()
	l, d := a.media, a.devices[c.alias]
	if l == nil || d.sub == nil || !d.online || mode == rc.AttachOnly && !d.available {
		a.mu.Unlock()
		return rc.ErrUnavailable
	}
	for _, active := range l.streams {
		if active.alias == c.alias {
			a.mu.Unlock()
			return rc.ErrBusy
		}
	}
	a.nextSession++
	id := a.nextSession
	p := &pull{alias: c.alias, packets: make(chan *rc.VideoPacket, 4), failed: make(chan error, 1)}
	l.streams[id] = p
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(l.streams, id)
		a.mu.Unlock()
	}()
	if err := l.command(ctx, c.alias, id, op); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return rc.ErrUnavailable
	}
	// Only a sent command needs a stop, even when the owner cancels.
	defer l.command(context.Background(), c.alias, id, wire.Media_STOP)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-p.failed:
			return err
		case packet, ok := <-p.packets:
			if !ok {
				return nil
			}
			if ctx.Err() == nil {
				emit(rc.Frame{Video: packet})
			}
		}
	}
}
