package virtualcam

import (
	"bytes"
	"time"

	rc "rosettacam"
	"rosettacam/internal/media"
)

// One meter per source quality, called serially before profile fan-out.
// Keep the learned rate between sessions, but never join samples across them.
type rateMeter struct {
	fps int

	at    time.Time
	seq   uint64
	codec rc.Codec
	pts   time.Duration
	jpeg  []byte

	timed    bool
	count    int
	span     time.Duration
	previous time.Duration
}

func (m *rateMeter) observe(u rc.Update) int {
	v := u.Frame.Video
	if u.State != rc.Live || v == nil && len(u.Frame.JPEG) == 0 {
		*m = rateMeter{fps: m.fps}
		return m.fps
	}
	// Compressed sequences are per input. Update.Sequence also includes
	// other qualities and alarm edges. JPEG ticks can repeat a picture.
	if v != nil && v.Sequence != 0 && v.Sequence == m.seq && v.Codec == m.codec ||
		v == nil && bytes.Equal(u.Frame.JPEG, m.jpeg) {
		return m.fps
	}
	d := u.At.Sub(m.at)
	gap := d < 0 || d > 2*time.Second
	timed := false
	if v != nil {
		gap = gap || v.Codec != m.codec || v.Sequence != m.seq+1
		if m.pts >= 0 && v.PTS > m.pts && v.PTS-m.pts <= time.Second {
			d, timed = v.PTS-m.pts, true
		}
		m.seq, m.codec, m.pts, m.jpeg = v.Sequence, v.Codec, v.PTS, nil
	} else {
		gap = gap || m.jpeg == nil
		m.seq, m.codec, m.pts, m.jpeg = 0, "", 0, u.Frame.JPEG
	}
	m.at = u.At
	if gap || d <= 0 || m.timed != timed {
		m.count, m.span, m.previous = 0, 0, 0
	}
	m.timed = timed
	if gap || d <= 0 {
		return m.fps
	}

	// Average two independent runs to absorb jitter and millisecond rounding.
	// Cap the difference at 20% of the shorter run. A single late picture
	// cannot change a learned rate: both runs must point the same way.
	const intervals = 6
	m.count++
	m.span += d
	if m.count == intervals {
		rate := func(span time.Duration) int {
			return min(media.MaxFPS, max(1, int((intervals*time.Second+span/2)/span)))
		}
		short, long := min(m.previous, m.span), max(m.previous, m.span)
		if long-short <= short/5 && (rate(short) < m.fps || rate(long) > m.fps) {
			m.fps = rate((short + long) / 2)
		}
		m.previous, m.span, m.count = m.span, 0, 0
	}
	return m.fps
}
