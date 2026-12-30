package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"sync"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
)

// Each position has its own independently decodable second of video.
// Only the immutable compressed pictures are retained after preparation.
type statusPhase struct {
	loop   []h264.AnnexB
	sparse h264.AnnexB
	jpeg   []byte
}

type statusCard [2]statusPhase

func (c *statusCard) fps() int { return len(c[0].loop) }

type clips map[rc.State]*statusCard
type profile struct {
	Config
	backend, device string
	hideIndicator   bool
}

type entry struct {
	ready  chan struct{}
	cancel context.CancelFunc
	refs   int
	clips  clips
	err    error
}

var cache = struct {
	sync.Mutex
	byProfile map[profile]*entry
}{byProfile: make(map[profile]*entry)}

func acquire(ctx context.Context, k profile) (clips, func(), error) {
	cache.Lock()
	e := cache.byProfile[k]
	if e == nil {
		// Startup belongs to all waiting cameras. Cancel only when the
		// last waiter leaves, including during a partially built GOP.
		build, cancel := context.WithCancel(context.Background())
		e = &entry{ready: make(chan struct{}), cancel: cancel}
		cache.byProfile[k] = e
		go func() {
			defer close(e.ready)
			e.clips, e.err = prepare(build, k)
		}()
	}
	e.refs++
	cache.Unlock()
	release := func() {
		cache.Lock()
		e.refs--
		last := e.refs == 0
		if last {
			delete(cache.byProfile, k)
		}
		cache.Unlock()
		if last {
			e.cancel()
			<-e.ready
		}
	}
	select {
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	case <-e.ready:
	}
	if e.err != nil {
		release()
		return nil, nil, e.err
	}
	return e.clips, release, nil
}

var statusLabels = map[rc.State]string{
	rc.Sleeping: "Camera sleeping", rc.Waking: "Waking camera", rc.Unavailable: "Unavailable",
}

func prepare(ctx context.Context, k profile) (clips, error) {
	result := make(clips)
	err := withCardEncoder(ctx, k, func(e *cardEncoder) error {
		for _, state := range []rc.State{rc.Sleeping, rc.Waking, rc.Unavailable} {
			card := new(statusCard)
			if err := e.encode(card, picture.RenderSlate(statusLabels[state], k.Width, k.Height)); err != nil {
				return fmt.Errorf("prepare %s stream: %w", state, err)
			}
			result[state] = card
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// A batch shares one short-lived worker and hardware context. Every phase
// starts with a forced IDR so the cached loops can play in any order.
type cardEncoder struct {
	*native
	hideIndicator bool
}

func withCardEncoder(ctx context.Context, k profile, build func(*cardEncoder) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := startNative(ctx, k.Config, k.backend, k.device)
	if err != nil {
		return err
	}
	err = build(&cardEncoder{native: n, hideIndicator: k.hideIndicator})
	diagnostic := n.close()
	if err != nil {
		return fmt.Errorf("encode %s status cards: %w %s", k.backend, err, diagnostic)
	}
	return nil
}

// New artwork goes through lossless PNG. When only the frame rate changes,
// pass nil to rebuild the loops directly from the cached phase JPEGs.
func (e *cardEncoder) encode(card *statusCard, art *image.RGBA) error {
	for side := range card {
		if art != nil && !e.hideIndicator {
			picture.DrawHeartbeat(art, side == 1)
		}
		phase, err := e.encodePhase(art, card[side].jpeg)
		if err != nil {
			return err
		}
		card[side] = phase
		if e.hideIndicator {
			// Both positions share the same immutable video and snapshot.
			card[1] = card[0]
			break
		}
	}
	return nil
}

func (e *cardEncoder) encodePhase(art *image.RGBA, snapshot []byte) (statusPhase, error) {
	if art == nil {
		if _, err := e.exchange(feedJPEG, snapshot); err != nil {
			return statusPhase{}, err
		}
	} else {
		var pngData, snap bytes.Buffer
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(&pngData, art); err != nil {
			return statusPhase{}, err
		}
		if _, err := e.exchange(feedPNG, pngData.Bytes()); err != nil {
			return statusPhase{}, err
		}
		if err := jpeg.Encode(&snap, art, &jpeg.Options{Quality: 88}); err != nil {
			return statusPhase{}, err
		}
		snapshot = snap.Bytes()
	}
	phase := statusPhase{loop: make([]h264.AnnexB, e.fps), jpeg: snapshot}
	for i := range phase.loop {
		au, err := e.encodeTick(i == 0)
		if err != nil {
			return statusPhase{}, err
		}
		if len(au) == 0 {
			return statusPhase{}, rc.ErrUnavailable
		}
		phase.loop[i] = au
	}
	if idr, ok := variableTiming(phase.loop[0]); ok {
		phase.sparse = idr
	}
	return phase, nil
}
