package media

import (
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
)

// Count clock ticks within each constant-rate span to keep the fractional
// remainder at e.g. 29 fps. A change never resets the running RTP timeline.
type timeline90k struct {
	started     bool
	rate        int
	base, ticks int64
}

func (c *timeline90k) next(rate int) int64 {
	if !c.started {
		c.started, c.rate = true, rate
		return 0
	}
	if rate != c.rate {
		c.base += c.ticks * 90000 / int64(c.rate)
		c.rate, c.ticks = rate, 0
	}
	c.ticks++
	return c.base + c.ticks*90000/int64(rate)
}

// Count every output clock tick, even when sparse playback skips a frame.
// A card or reader change needs an immediate IDR, but must not delay the
// next switch of the two blocks. Keep GOP position separate from phase.
type statusCadence struct {
	card      *statusCard
	phase     int
	ticks     int
	index     int
	requested bool
}

func (c *statusCadence) next(card *statusCard, requested bool) h264.AnnexB {
	if c.card != nil && c.card.fps() != card.fps() {
		*c = statusCadence{}
	}
	if c.ticks == card.fps() {
		c.phase ^= 1
		c.ticks = 0
	}
	if c.ticks == 0 || c.card != card || requested != c.requested {
		c.index = 0
		c.card, c.requested = card, requested
	}
	i := c.index
	c.ticks++
	c.index++
	frame := &card[c.phase]
	if requested && frame.sparse != nil {
		if i == 0 {
			return frame.sparse
		}
		return nil
	}
	return frame.loop[i]
}

// Live frames are suppressed BEFORE encoding. Dropping any emitted P frame
// would also break future frames that reference it. A reader that did not
// request dynamic timing takes priority as soon as it joins.
type liveCadence struct {
	fps        int
	variable   bool
	gopTicks   int
	quietTicks int
	timed      bool
	sample     time.Duration
	pts        int64
}

func (c *liveCadence) observe(r *result, requested bool) {
	c.gopTicks++
	c.quietTicks++
	if !requested {
		c.variable = false
	}
	if len(r.au) == 0 {
		return
	}
	c.quietTicks = 0
	if h264.IsRandomAccess(r.au) {
		c.gopTicks = 0
		if requested {
			r.au, c.variable = variableTiming(r.au)
		}
	}
}

// Jobs are submitted one tick before their result can be published.
// Refresh on the first picture after a second. Re-encode the last picture
// only if the input has been silent for a whole second.
func (c *liveCadence) refresh() bool {
	return c.variable && c.gopTicks >= c.fps-1
}

func (c *liveCadence) due(hasInput bool) bool {
	return hasInput || !c.variable || c.quietTicks >= c.fps-1
}

// Two source pictures can arrive on the same tick after a network delay.
// Save at most one for the next tick if the profile can keep up. Allow for
// millisecond rounding of source timestamps. Faster sources are downsampled.
func (c *liveCadence) keepLast(frames []rc.Frame) bool {
	n := len(frames)
	if !c.variable || n < 2 {
		return false
	}
	a, b := frames[n-2].Video, frames[n-1].Video
	if a == nil || b == nil || a.PTS < 0 || b.PTS <= a.PTS || a.PTS != a.DTS || b.PTS != b.DTS {
		return false
	}
	d := b.PTS - a.PTS
	return d <= time.Second && d >= time.Second/time.Duration(c.fps)-time.Millisecond
}

// Anchor source-relative timestamps to the profile's 90 kHz timeline.
// Smooth sub-tick arrival jitter, but never let missing, reordered, faster
// than configured or discontinuous input take over the output clock.
func (c *liveCadence) timestamp(tick int64, r result) int64 {
	pts := tick
	if c.variable && c.timed && r.timed && r.sample > c.sample {
		d := r.sample - c.sample
		if d <= time.Second {
			elapsed := int64((d*90000 + time.Second/2) / time.Second)
			period := int64(90000 / c.fps)
			want := c.pts + elapsed
			// Never borrow time from the next tick. It could be a switch
			// back to the fixed clock or an immediate sleep transition.
			if elapsed >= period && want > tick-period && want <= tick {
				pts = want
			}
		}
	}
	c.timed, c.sample, c.pts = c.variable && r.timed, r.sample, pts
	return pts
}
