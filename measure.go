package rosettacam

import (
	"bytes"
	"time"
)

// FrameRateSamples collects timing for one private camera operation. The
// zero value requests no samples. Only a completed rate leaves the operation.
type FrameRateSamples struct {
	inputs map[string]*rateMeter
}

func newFrameRateSamples(tracks map[string]*track) FrameRateSamples {
	r := FrameRateSamples{inputs: make(map[string]*rateMeter)}
	for quality, t := range tracks {
		if t.rate != nil && t.rate.fps == 0 {
			r.inputs[quality] = new(rateMeter)
		}
	}
	return r
}

// Observe reports whether more frames of this quality are needed. Call
// serially in source order. Private frames never enter a recorder queue.
func (r FrameRateSamples) Observe(quality string, frame Frame) bool {
	m := r.inputs[quality]
	if m == nil || m.fps != 0 {
		return false
	}
	if frame.Video != nil {
		v := *frame.Video
		if _, valid := inspectVideo(&v); !valid {
			*m = rateMeter{}
			return true
		}
		v.Sequence = m.seq + 1
		frame.Video = &v
	}
	return m.observe(Update{State: Live, Frame: frame, At: time.Now()}) == 0
}

func (r FrameRateSamples) apply(tracks map[string]*track) {
	for quality, m := range r.inputs {
		if m.fps != 0 {
			tracks[quality].rate.fps = m.fps
		}
	}
}

// One meter per source quality, called serially before profile fan-out.
// The first stable estimate lasts for the device's lifetime. Partial
// measurements never span sessions.
type rateMeter struct {
	fps int

	at    time.Time
	seq   uint64
	codec Codec
	pts   time.Duration
	jpeg  []byte

	timed    bool
	count    int
	span     time.Duration
	previous time.Duration
}

func (m *rateMeter) observe(u Update) int {
	if m.fps != 0 {
		return m.fps
	}
	v := u.Frame.Video
	if u.State != Live || v == nil && len(u.Frame.JPEG) == 0 {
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
			*m = rateMeter{fps: max(1, fps)}
			return m.fps
		}
		m.previous, m.span, m.count = m.span, 0, 0
	}
	return 0
}
