package rosettacam

import "time"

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
	var valid bool
	if frame.Video != nil {
		_, valid = inspectVideo(frame.Video)
	} else {
		valid = validFrame(frame)
	}
	if !valid {
		m.reset()
		return true
	}
	return m.observe(frame, time.Now()) == 0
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
	codec Codec
	pts   time.Duration

	timed    bool
	count    int
	span     time.Duration
	previous time.Duration
}

func (m *rateMeter) reset() {
	if m != nil && m.fps == 0 {
		*m = rateMeter{}
	}
}

// Count valid camera callbacks, including identical pictures of a static
// scene. Recorder ticks and alarm updates never reach this meter.
func (m *rateMeter) observe(frame Frame, at time.Time) int {
	if m.fps != 0 {
		return m.fps
	}
	var codec Codec
	var pts time.Duration
	if v := frame.Video; v != nil {
		codec, pts = v.Codec, v.PTS
	}
	d := at.Sub(m.at)
	gap := m.at.IsZero() || d < 0 || d > 2*time.Second || codec != m.codec
	timed := m.pts >= 0 && pts > m.pts && pts-m.pts <= time.Second
	if timed {
		d = pts - m.pts
	}
	m.at, m.codec, m.pts = at, codec, pts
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
			*m = rateMeter{fps: max(1, fps)}
			return m.fps
		}
		m.previous, m.span, m.count = m.span, 0, 0
	}
	return 0
}
