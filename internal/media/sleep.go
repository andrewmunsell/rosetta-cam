package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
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

func (v *lastView) capture(n *native) {
	for _, frame := range v.tail {
		if err := n.feed(frame); err != nil {
			return
		}
	}
	if data, err := n.exchange(background, nil); err == nil && len(data) > 0 {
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

func (p *Pipeline) renderViews(ctx context.Context, views <-chan lastView, calibrate <-chan int, k profile, release func(), fallback bool, clock sleepClock) {
	defer func() { release() }()
	for {
		select {
		case <-ctx.Done():
			return
		case fps := <-calibrate:
			next := k
			next.FPS = fps
			cards, drop, err := acquire(ctx, next)
			if err != nil && ctx.Err() == nil && next.backend == "intel" && fallback {
				next.backend, next.device = "software", ""
				cards, drop, err = acquire(ctx, next)
			}
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("could not prepare measured %d fps cards: %v", fps, err)
				}
				continue
			}
			// A short previous session may have left a personalized scene.
			// Retain that artwork without retaining or requesting the raw frame.
			p.mu.Lock()
			old := p.personal
			p.mu.Unlock()
			personal, err := old.retime(ctx, next, fallback)
			if err != nil {
				drop()
				if ctx.Err() == nil {
					log.Printf("could not retime status cards: %v", err)
				}
				continue
			}
			p.mu.Lock()
			p.standard, p.personal = cards, personal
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
	for _, card := range []*statusCard{&out.sleeping, &out.waking} {
		src, err := jpeg.Decode(bytes.NewReader(card[0].jpeg))
		if err != nil {
			return nil, err
		}
		art := image.NewRGBA(src.Bounds())
		draw.Draw(art, art.Bounds(), src, src.Bounds().Min, draw.Src)
		updated, err := encodeStatus(ctx, k, art, fallback)
		if err != nil {
			return nil, err
		}
		for side := range card {
			updated[side].jpeg = card[side].jpeg
		}
		*card = updated
	}
	return &out, nil
}

func buildViewCards(ctx context.Context, k profile, data []byte, fallback bool, subtitle string) (*viewCards, error) {
	var src image.Image
	if len(data) > 0 {
		// Bound allocation even if a worker supplied an invalid JPEG.
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width > 640 || cfg.Height > 640 {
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
	sleeping, waking := picture.RenderStatusPair(src, k.Width, k.Height, subtitle)
	var card viewCards
	var err error
	if card.sleeping, err = encodeStatus(ctx, k, sleeping, fallback); err != nil {
		return nil, err
	}
	if card.waking, err = encodeStatus(ctx, k, waking, fallback); err != nil {
		return nil, err
	}
	return &card, nil
}

func encodeStatus(ctx context.Context, k profile, art *image.RGBA, fallback bool) (statusCard, error) {
	if err := ctx.Err(); err != nil {
		return statusCard{}, err
	}
	card, err := encodeCard(ctx, k, art)
	if err != nil && ctx.Err() == nil && k.backend == "intel" && fallback {
		log.Printf("Intel status card unavailable (%v), switching to software for this card", err)
		k.backend, k.device = "software", ""
		card, err = encodeCard(ctx, k, art)
	}
	return card, err
}
