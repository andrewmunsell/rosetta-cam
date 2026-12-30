package media

import (
	"log"
	"time"

	rc "rosettacam"
)

// Only proxy timestamps and bounded media properties leave the pipeline.
// A camera can provide a picture without a preceding Waking update.
type startupTiming struct {
	waking, input, worker, encoded time.Time
}

func (t *startupTiming) transition(u rc.Update) {
	switch u.State {
	case rc.Waking:
		*t = startupTiming{waking: u.At}
	case rc.Live:
		t.input = u.At
	default:
		*t = startupTiming{}
	}
}

func (t *startupTiming) report(cfg Config, stats Stats) {
	source := int64(-1)
	if !t.waking.IsZero() {
		source = t.input.Sub(t.waking).Milliseconds()
	}
	log.Printf("perf output=%dx%d backend=%s source_ms=%d admission_ms=%d encode_ms=%d publish_ms=%d fallbacks=%d drops=%d",
		cfg.Width, cfg.Height, stats.Backend, source, t.worker.Sub(t.input).Milliseconds(),
		t.encoded.Sub(t.worker).Milliseconds(), time.Since(t.encoded).Milliseconds(), stats.Fallbacks, stats.Drops)
}
