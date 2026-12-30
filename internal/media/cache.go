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
	for state, label := range statusLabels {
		card, err := encodeCard(ctx, k, picture.RenderSlate(label, k.Width, k.Height))
		if err != nil {
			return nil, fmt.Errorf("prepare %s %s stream: %w", k.backend, state, err)
		}
		result[state] = &card
	}
	return result, nil
}

// encodeCard takes ownership of the canvas. Both positions use a single
// native worker, including when the profile uses hardware acceleration.
func encodeCard(ctx context.Context, k profile, art *image.RGBA) (statusCard, error) {
	n, err := startNative(ctx, k.Config, k.backend, k.device)
	if err != nil {
		return statusCard{}, err
	}
	var card statusCard
	for side := range card {
		if !k.hideIndicator {
			picture.DrawHeartbeat(art, side == 1)
		}
		card[side], err = n.encodePhase(art)
		if err != nil {
			break
		}
		if k.hideIndicator {
			// Both positions share the same immutable video and snapshot.
			card[1] = card[0]
			break
		}
	}
	diagnostic := n.close()
	if err != nil {
		return statusCard{}, fmt.Errorf("encode card: %w %s", err, diagnostic)
	}
	return card, nil
}

func (n *native) encodePhase(art *image.RGBA) (statusPhase, error) {
	var pngData, snap bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&pngData, art); err != nil {
		return statusPhase{}, err
	}
	if _, err := n.exchange(feedPNG, pngData.Bytes()); err != nil {
		return statusPhase{}, err
	}
	if err := jpeg.Encode(&snap, art, &jpeg.Options{Quality: 88}); err != nil {
		return statusPhase{}, err
	}
	phase := statusPhase{loop: make([]h264.AnnexB, n.fps), jpeg: snap.Bytes()}
	for i := range phase.loop {
		au, err := n.encodeTick(i == 0)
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
