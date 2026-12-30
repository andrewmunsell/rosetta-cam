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

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
)

// A sleeping card belongs to one output for its lifetime. Retain only the
// composed image and its video loop, never an unblurred camera frame.
type sleepCard struct {
	loop []h264.AnnexB
	jpeg []byte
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

// The input loop never waits on rendering. A single renderer takes only the
// newest queued view if the camera cycles faster than a card can be built.
// Calls are serialized under p.mu.
func (p *Pipeline) offerView(v lastView) {
	if p.views == nil || v.epoch < p.viewEpoch {
		return
	}
	// With no usable picture, preserve a previous capture if one exists.
	// Otherwise the blue background can still show the observed sleep time.
	if len(v.image) == 0 && p.hasPicture {
		return
	}
	select {
	case <-p.views:
	default:
	}
	p.viewEpoch = v.epoch
	p.hasPicture = len(v.image) > 0
	p.views <- v
}

func (p *Pipeline) renderViews(ctx context.Context, views <-chan lastView, k profile, fallback bool, clock sleepClock) {
	for {
		select {
		case <-ctx.Done():
			return
		case view := <-views:
			card, err := makeSleepCard(ctx, k, view.image, fallback, clock.subtitle(view.since))
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("sleeping background unavailable (%s): %v", k.backend, err)
				continue
			}
			p.mu.Lock()
			if p.viewEpoch == view.epoch {
				p.sleeping = card
			}
			p.mu.Unlock()
		}
	}
}

func makeSleepCard(ctx context.Context, k profile, data []byte, fallback bool, subtitle string) (*sleepCard, error) {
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
	art := picture.RenderSleepingSince(src, k.Width, k.Height, subtitle)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	loop, err := encodeCard(ctx, k, art)
	if err != nil && ctx.Err() == nil && k.backend == "intel" && fallback {
		log.Printf("Intel sleeping card unavailable (%v), switching to software for this card", err)
		k.backend, k.device = "software", ""
		loop, err = encodeCard(ctx, k, art)
	}
	if err != nil {
		return nil, err
	}
	var snap bytes.Buffer
	if err = jpeg.Encode(&snap, art, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return &sleepCard{loop: loop, jpeg: snap.Bytes()}, nil
}
