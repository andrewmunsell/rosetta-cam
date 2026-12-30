package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"log"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
)

// Both cards belong to one profile. Swap them together so an immediate
// wake can never reveal a different scene or need a live encoder.
type viewCards struct {
	sleeping, waking statusCard
	// Only needed until the profile locks. Keep softened pixels without
	// the overlaid text so a resize can render everything at native size.
	backdrop *picture.Backdrop
	subtitle string
}

func (c *viewCards) forState(state rc.State) *statusCard {
	if c != nil {
		switch state {
		case rc.Sleeping:
			return &c.sleeping
		case rc.Waking:
			return &c.waking
		}
	}
	return nil
}

// A live decoder can still have a job in flight when the camera stops.
// Closing jobs orders the final readback after that job. The remaining
// inter pictures must be consumed by the same decoder in sequence.
type lastView struct {
	epoch uint64
	since time.Time
	ready bool
	tail  []rc.Frame
	image []byte
}

func (v *lastView) capture(n *native, op byte) {
	for _, frame := range v.tail {
		if err := n.feed(frame); err != nil {
			return
		}
	}
	if data, err := n.exchange(op, nil); err == nil && len(data) > 0 {
		v.image = data
	}
}

// The core gives legacy JPEG readers this synthetic preview when a
// compressed packet arrives without a real picture.
var noPreview = sync.OnceValue(func() []byte { return picture.Slate("Live video") })

// Called under p.mu on the falling edge of live input. An existing camera
// preview is a fallback if the decoder cannot supply its last picture.
func (p *Pipeline) finishView() {
	v := &lastView{epoch: p.epoch, image: p.preview}
	if p.last.Video == nil || len(v.image) == 0 && len(p.last.JPEG) > 0 && !bytes.Equal(p.last.JPEG, noPreview()) {
		v.image = p.last.JPEG
	}
	p.ending = v
	if s := p.active; s != nil {
		s.final = v
		v.tail = p.pending
		s.deadline = time.Now().Add(time.Second)
		close(s.jobs)
	} else {
		v.ready = true
	}
}

// Capture and sleep can arrive in either order, especially across an
// outage. Only the first Sleeping edge after live input sets the time.
// The session's final image is safe to read once the decoder has closed.
func (p *Pipeline) queueIfReady() {
	v := p.ending
	if p.views == nil || v == nil || !v.ready || v.since.IsZero() {
		return
	}
	p.ending = nil
	p.offerView(*v)
}

// RefreshBackground queues artwork only. A real view that started while
// the still was being decoded takes precedence, including its sleep time.
func (p *Pipeline) RefreshBackground(capturedAt time.Time, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(data) == 0 || p.state != rc.Sleeping || p.ending != nil || !p.sleepSince.Before(capturedAt) {
		return
	}
	p.offerView(lastView{epoch: p.epoch, image: data, since: p.sleepSince})
}

// The first capture can arrive while the initial cards are encoding.
func (p *Pipeline) viewQueue() chan lastView {
	if p.views == nil {
		p.views = make(chan lastView, 1)
	}
	return p.views
}

// The input loop never waits on rendering. A single renderer takes only the
// newest queued view if the camera cycles faster than a card can be built.
// Calls are serialized under p.mu.
func (p *Pipeline) offerView(v lastView) {
	if v.epoch < p.viewEpoch {
		return
	}
	// With no usable picture, preserve a previous capture if one exists.
	// Otherwise the blue background can still show the observed sleep time.
	if len(v.image) == 0 && p.hasPicture {
		return
	}
	views := p.viewQueue()
	select {
	case <-views:
	default:
	}
	p.viewEpoch = v.epoch
	p.hasPicture = len(v.image) > 0
	views <- v
}

func (p *Pipeline) renderViews(ctx context.Context, views <-chan lastView, calibrate <-chan Config, k profile, release func(), fallback bool, clock sleepClock) {
	defer func() { release() }()
	for {
		select {
		case <-ctx.Done():
			return
		case target := <-calibrate:
			calibrate = nil
			p.mu.Lock()
			old := p.personal
			var bg *picture.Backdrop
			if old != nil {
				bg, old.backdrop = old.backdrop, nil
			}
			if k.Config == target {
				p.provisional = false
				p.mu.Unlock()
				continue
			}
			p.mu.Unlock()
			next := k
			next.Config = target
			cards, drop, err := acquire(ctx, next)
			if err != nil && ctx.Err() == nil && next.backend == "intel" && fallback {
				next.backend, next.device = "software", ""
				cards, drop, err = acquire(ctx, next)
			}
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("could not prepare measured %dx%d at %d fps cards: %v", next.Width, next.Height, next.FPS, err)
				}
				continue
			}
			var personal *viewCards
			if old != nil && (k.Width != next.Width || k.Height != next.Height) {
				sleep, wake := bg.RenderStatusPair(next.Width, next.Height, old.subtitle)
				personal, err = new(viewCards).encode(ctx, next, fallback, sleep, wake)
			} else {
				personal, err = old.retime(ctx, next, fallback)
			}
			if err != nil {
				drop()
				if ctx.Err() == nil {
					log.Printf("could not recalibrate status cards: %v", err)
				}
				continue
			}
			p.mu.Lock()
			p.standard, p.personal, p.cfg = cards, personal, target
			p.provisional = false
			p.cardJPEG = nil
			p.mu.Unlock()
			release()
			k, release = next, drop
		case view := <-views:
			card, err := buildViewCards(ctx, k, view.image, fallback, clock.subtitle(view.since))
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("sleeping background unavailable (%s): %v", k.backend, err)
				continue
			}
			if calibrate == nil {
				card.backdrop = nil
			}
			p.mu.Lock()
			if p.viewEpoch == view.epoch {
				p.personal = card
			}
			p.mu.Unlock()
		}
	}
}

func (c *viewCards) retime(ctx context.Context, k profile, fallback bool) (*viewCards, error) {
	if c == nil {
		return nil, nil
	}
	out := *c
	return out.encode(ctx, k, fallback, nil, nil)
}

func buildViewCards(ctx context.Context, k profile, data []byte, fallback bool, subtitle string) (*viewCards, error) {
	var src image.Image
	if len(data) > 0 {
		// Bound allocation even if a worker supplied an invalid JPEG.
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err == nil && max(cfg.Width, cfg.Height) > backgroundEdge {
			// A session that ended before its first output tick can leave
			// the adapter's full-size JPEG in place of a worker thumbnail.
			data, err = BackgroundJPEG(ctx, rc.Frame{JPEG: data}, Acceleration{})
			if err != nil {
				return nil, err
			}
			cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
		}
		if err != nil || max(cfg.Width, cfg.Height) > backgroundEdge {
			return nil, fmt.Errorf("invalid background dimensions")
		}
		src, err = jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := &viewCards{backdrop: picture.NewBackdrop(src, k.Width, k.Height), subtitle: subtitle}
	sleeping, waking := c.backdrop.RenderStatusPair(k.Width, k.Height, subtitle)
	return c.encode(ctx, k, fallback, sleeping, waking)
}

// Retry the entire pair on one backend. No partially encoded card is
// published, and the previous pair remains available during preparation.
func (c *viewCards) encode(ctx context.Context, k profile, fallback bool, sleeping, waking *image.RGBA) (*viewCards, error) {
	build := func(e *cardEncoder) error {
		if err := e.encode(&c.sleeping, sleeping); err != nil {
			return err
		}
		return e.encode(&c.waking, waking)
	}
	err := withCardEncoder(ctx, k, build)
	if err != nil && ctx.Err() == nil && k.backend == "intel" && fallback {
		log.Printf("Intel status cards unavailable (%v), switching to software for this pair", err)
		k.backend, k.device = "software", ""
		err = withCardEncoder(ctx, k, build)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}
