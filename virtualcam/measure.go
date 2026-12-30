package virtualcam

import (
	"bytes"
	"time"

	rc "rosettacam"
	"rosettacam/internal/media"
)

// One meter per source quality, called serially before profile fan-out.
// The first stable estimate lasts for the device's lifetime. Partial
// measurements never span sessions.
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
	if m.fps != 0 {
		return m.fps
	}
	v := u.Frame.Video
	if u.State != rc.Live || v == nil && len(u.Frame.JPEG) == 0 {
		*m = rateMeter{}
		return 0
	}
	// Compressed sequences are per input. Update.Sequence also includes
	// other qualities and alarm edges. JPEG ticks can repeat a picture.
	if v != nil && v.Sequence != 0 && v.Sequence == m.seq && v.Codec == m.codec ||
		v == nil && bytes.Equal(u.Frame.JPEG, m.jpeg) {
		return 0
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
		return 0
	}

	// Average two independent runs to absorb jitter and millisecond rounding.
	// Require agreement within 12.5%. A burst with only 1 ms between
	// pictures can come from the adapter's minimum arrival-time increment.
	const intervals = 6
	m.count++
	m.span += d
	if m.count == intervals {
		short, long := min(m.previous, m.span), max(m.previous, m.span)
		if short > intervals*time.Millisecond && long-short <= short/8 {
			span := short + long
			fps := int((2*intervals*time.Second + span/2) / span)
			// Release the JPEG reference and all timing history immediately.
			*m = rateMeter{fps: min(media.MaxFPS, max(1, fps))}
			return m.fps
		}
		m.previous, m.span, m.count = m.span, 0, 0
	}
	return 0
}
