package rosettacam

import (
	"image"
	"time"
)

// Two runs of six intervals. A fixed-rate live output samples the same
// number of pictures even though it needs no timing estimate.
const rateIntervals = 6

// Each input quality has a single sampling window, shared by all requested
// measurements. Complete values survive session boundaries. The remaining
// work can continue on the next pull without touching locked values.
type streamMeter struct {
	pending  MeasurementRequest
	measured StreamMeasurements
	rate     rateMeter
	largest  image.Point
	frames   int
}

// Only the initial frame-rate estimate may extend a private capture.
func (m *streamMeter) observe(frame Frame, at time.Time, independent bool) bool {
	if m.pending == 0 {
		return false
	}
	if m.pending&MeasureResolution != 0 && independent {
		w, h := sourceDimensions(frame)
		// Compare whole pictures. Never combine axes from different sizes.
		if w*h > m.largest.X*m.largest.Y {
			m.largest = image.Pt(w, h)
		}
	}
	m.frames++
	if m.pending&MeasureFrameRate != 0 {
		if m.rate.observe(frame, at) == 0 {
			return true
		}
		m.measured.FPS = m.rate.fps
		m.pending &^= MeasureFrameRate
	}
	if m.frames >= 2*rateIntervals+1 || m.measured.FPS != 0 {
		m.finish()
	}
	return false
}

// Complete all requested measurements from the same sampling window.
// A short pull can supply a size when no rate estimate is needed. If the
// rate was still pending, discard the partial sample and try next session.
func (m *streamMeter) finish() {
	if m.pending&MeasureFrameRate == 0 && m.largest.X > 0 {
		m.measured.Width, m.measured.Height = m.largest.X, m.largest.Y
		m.pending &^= MeasureResolution
	}
	m.resetWindow()
}

// Incomplete samples cannot cross a loss of continuity. Keep locked values.
func (m *streamMeter) resetWindow() {
	m.frames, m.largest = 0, image.Point{}
	m.rate.reset()
}

// StreamSamples collects input metadata for one private video operation.
// The zero value requests no samples. A native still ignores this collector.
type StreamSamples struct {
	inputs map[string]*streamMeter
}

func newStreamSamples(tracks map[string]*track) StreamSamples {
	r := StreamSamples{inputs: make(map[string]*streamMeter)}
	for quality, t := range tracks {
		if t.pending != 0 {
			sample := t.streamMeter
			r.inputs[quality] = &sample
		}
	}
	return r
}

// Observe reports whether more frames of this quality are needed. Call
// serially in source order. Private frames never enter a recorder queue.
func (r StreamSamples) Observe(quality string, frame Frame) bool {
	m := r.inputs[quality]
	if m == nil {
		return false
	}
	var valid, independent bool
	if frame.Video != nil {
		independent, valid = inspectVideo(frame.Video)
	} else {
		independent, valid = true, validFrame(frame)
	}
	if !valid {
		m.resetWindow()
		return m.pending&MeasureFrameRate != 0
	}
	return m.observe(frame, time.Now(), independent)
}

func (r StreamSamples) apply(tracks map[string]*track) {
	for quality, m := range r.inputs {
		// A private pull holds the source until it returns. Its measurements
		// commit together only if the capture succeeded and was not cancelled.
		m.finish()
		tracks[quality].streamMeter = *m
	}
}

// One meter per source quality, called serially before profile fan-out.
// The first stable estimate lasts for the device's lifetime. Partial
// measurements never span sessions.
type rateMeter struct {
	fps int

	at       time.Time
	codec    Codec
	pts, dts time.Duration

	timed    bool
	count    int
	span     time.Duration
	previous time.Duration
}

func (m *rateMeter) reset() {
	if m.fps == 0 {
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
	var pts, dts time.Duration
	if v := frame.Video; v != nil {
		codec, pts, dts = v.Codec, v.PTS, v.DTS
	}
	d := at.Sub(m.at)
	gap := m.at.IsZero() || d < 0 || d > 2*time.Second || codec != m.codec
	// Adapters emit in decode order. With B-frames the presentation
	// timestamp can move backwards even when decode times are steady.
	step := pts - m.pts
	if dts != 0 || m.dts != 0 {
		step = dts - m.dts
	}
	timed := step > 0 && step <= time.Second
	if timed {
		d = step
	}
	m.at, m.codec, m.pts, m.dts = at, codec, pts, dts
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
	m.count++
	m.span += d
	if m.count == rateIntervals {
		short, long := min(m.previous, m.span), max(m.previous, m.span)
		if short > rateIntervals*time.Millisecond && long-short <= short/8 {
			span := short + long
			fps := int((2*rateIntervals*time.Second + span/2) / span)
			*m = rateMeter{fps: max(1, fps)}
			return m.fps
		}
		m.previous, m.span, m.count = m.span, 0, 0
	}
	return 0
}
