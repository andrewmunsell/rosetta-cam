package media

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"sync"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
)

// One second of independently decodable video per static state. Each
// virtual camera owns its own position and RTP clock. No goroutine, encoder
// or GPU surface is retained by a completed cache entry.
type clips map[rc.State][]h264.AnnexB
type profile struct {
	Config
	backend, device string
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
		// Only the startup cache builder sends lossless artwork to libav.
		// No JPEG preview is on the video path for these states.
		var art bytes.Buffer
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(&art, picture.RenderSlate(label, k.Width, k.Height)); err != nil {
			return nil, err
		}
		n, err := startNative(ctx, k.Config, k.backend, k.device)
		if err != nil {
			return nil, err
		}
		_, err = n.exchange(feedPNG, art.Bytes())
		for i := 0; i < k.FPS && err == nil; i++ {
			var au h264.AnnexB
			au, err = n.encode()
			if err == nil && len(au) == 0 {
				err = rc.ErrUnavailable
			}
			result[state] = append(result[state], au)
		}
		diagnostic := n.close()
		if err != nil {
			return nil, fmt.Errorf("prepare %s %s stream: %w %s", k.backend, state, err, diagnostic)
		}
	}
	return result, nil
}
