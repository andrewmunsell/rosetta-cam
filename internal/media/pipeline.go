package media

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
)

// A Limiter is shared by every virtual camera in a configuration. Slot
// contention never blocks event handling, passive slates or other cameras.
type Limiter struct{ slots chan struct{} }

func NewLimiter(maxLive int) (*Limiter, error) {
	if maxLive < 0 || maxLive > 1024 {
		return nil, errors.New("maxConcurrentTranscodes must be between 0 and 1024")
	}
	if maxLive == 0 {
		return nil, nil
	}
	return &Limiter{make(chan struct{}, maxLive)}, nil
}
func (l *Limiter) acquire() bool {
	if l == nil {
		return true
	}
	select {
	case l.slots <- struct{}{}:
		return true
	default:
		return false
	}
}
func (l *Limiter) release() {
	if l != nil {
		<-l.slots
	}
}

type Stats struct {
	LiveFrames, CachedFrames, Failures, Starts, Fallbacks, Drops uint64
	Backend                                                      string
}

// Pipeline keeps an output clock independent of camera PTS and child restarts.
// Submit takes ownership of immutable inputs and never waits for a decoder.
type Pipeline struct {
	// Status customizes the cached artwork. Set it before first use.
	Status StatusOptions

	cfg   Config
	accel Acceleration
	limit *Limiter
	ready chan struct{} // an independent picture can start a decoder between ticks
	trace bool

	mu          sync.Mutex
	provisional bool
	state       rc.State
	epoch       uint64
	last        rc.Frame
	pending     []rc.Frame
	bytes       int
	stats       Stats
	cardJPEG    func() []byte
	views       chan lastView
	viewEpoch   uint64
	hasPicture  bool
	ending      *lastView
	sleepSince  time.Time
	personal    *viewCards
	standard    clips
	status      statusCadence
	preview     []byte
	previewTime time.Time
	wantPreview chan struct{}
	active      *session
	startup     startupTiming
}

func NewPipeline(cfg Config, accel Acceleration, limit *Limiter) *Pipeline {
	return &Pipeline{
		cfg: cfg, accel: accel, limit: limit, state: rc.Sleeping,
		ready: make(chan struct{}, 1), trace: os.Getenv("ROSETTA_CAM_TRACE_PERFORMANCE") == "1",
	}
}

func (p *Pipeline) Stats() Stats { p.mu.Lock(); defer p.mu.Unlock(); return p.stats }

func (p *Pipeline) invalidate() {
	p.epoch++
	p.pending = nil
	p.bytes = 0
	p.cardJPEG = nil
	p.preview = nil
	p.previewTime = time.Time{}
	p.active = nil
	if p.wantPreview != nil {
		close(p.wantPreview)
		p.wantPreview = nil
	}
}

const (
	maxQueued = 64
	maxBytes  = 16 << 20
)

func (p *Pipeline) Submit(u rc.Update) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.trace && p.state != u.State {
		p.startup.transition(u)
	}
	if p.state == rc.Live && u.State != rc.Live {
		p.finishView()
	}
	if u.State == rc.Live && p.state != rc.Live {
		// A reconnect during an outage supersedes any unfinished capture.
		p.ending = nil
	}
	if u.State == rc.Sleeping && p.ending != nil && p.ending.since.IsZero() {
		p.ending.since = u.At
		if p.ending.since.IsZero() {
			p.ending.since = time.Now()
		}
		p.sleepSince = p.ending.since
		p.queueIfReady()
	}
	v, old := u.Frame.Video, p.last.Video
	switch {
	case p.state != u.State || (v == nil) != (old == nil):
		p.invalidate()
	case v != nil:
		if v.Sequence == old.Sequence { // repeated on an alarm edge
			return
		}
		if v.Codec != old.Codec || v.Sequence != old.Sequence+1 {
			p.invalidate()
		}
	}
	p.state, p.last = u.State, u.Frame
	if u.State != rc.Live {
		return
	}
	if v == nil {
		// JPEGs are independent. Decode only the latest one per output tick.
		p.pending = []rc.Frame{u.Frame}
		p.bytes = len(u.Frame.JPEG)
	} else {
		// Only the most recent preview (p.last) is useful for snapshots.
		u.Frame.JPEG = nil
		if len(p.pending) >= maxQueued || p.bytes+len(v.Data) > maxBytes {
			p.stats.Drops += uint64(len(p.pending))
			p.invalidate()
		}
		p.pending = append(p.pending, u.Frame)
		p.bytes += len(v.Data)
	}
	if p.active == nil && (v == nil || v.Keyframe) {
		select {
		case p.ready <- struct{}{}:
		default:
		}
	}
}

func (p *Pipeline) cardFor(state rc.State) *statusCard {
	if card := p.personal.forState(state); card != nil {
		return card
	}
	return p.standard[state]
}

// Live preview requests share one readback per second. A status
// snapshot uses the same composed card as the continuous H.264 output.
func (p *Pipeline) Snapshot() []byte {
	p.mu.Lock()
	if p.active != nil && p.last.Video != nil && time.Since(p.previewTime) > time.Second {
		if p.wantPreview == nil {
			p.wantPreview = make(chan struct{})
			p.active.snapshot <- struct{}{}
		}
		wait := p.wantPreview
		p.mu.Unlock()
		select {
		case <-wait:
		case <-time.After(500 * time.Millisecond):
		}
		p.mu.Lock()
	}
	// A transition can interrupt a live readback. Recheck the state
	// under the lock before choosing the image.
	if card := p.cardFor(p.state); card != nil {
		data := card[p.status.phase].jpeg
		p.mu.Unlock()
		return data
	}
	if label, ok := statusLabels[p.state]; ok {
		// Only reachable outside playback, before the cache is prepared
		// or after shutdown. Keep the draw outside the lock.
		if p.cardJPEG == nil {
			cfg, err := p.cfg.Normalize()
			if err != nil {
				p.mu.Unlock()
				return nil
			}
			p.cardJPEG = sync.OnceValue(func() []byte {
				return picture.NamedSlateAt(label, p.Status.CameraName, cfg.Width, cfg.Height)
			})
		}
		render := p.cardJPEG
		p.mu.Unlock()
		return render()
	}
	defer p.mu.Unlock()
	if p.preview != nil {
		return p.preview
	}
	return p.last.JPEG
}

type result struct {
	cfg     Config
	au      h264.AnnexB
	err     error
	sample  time.Duration
	timed   bool
	startup *startupTiming
}

type job struct {
	frames  []rc.Frame
	refresh bool
	cfg     Config
}

type session struct {
	epoch        uint64
	snapshot     chan struct{}
	initial      []rc.Frame
	initialBytes int
	replayClosed bool
	cancel       context.CancelFunc
	jobs         chan job
	cadence      liveCadence
	results      chan result
	done         chan struct{}
	inflight     bool
	deadline     time.Time
	final        *lastView
}

func (s *session) stop() {
	s.cancel()
	<-s.done
}

// Each live session owns exactly one native process. A stalled pipe must
// never hold the proxy mutex or prevent status cards from being published.
func (p *Pipeline) startSession(ctx context.Context, k profile) *session {
	ctx, cancel := context.WithCancel(ctx)
	// If this session ends before calibration completes, the output can
	// still include temporary letterboxing. Fit the source just once.
	capture := background
	if p.provisional {
		capture = still
	}
	s := &session{
		epoch: p.epoch, cancel: cancel, snapshot: make(chan struct{}, 1),
		jobs: make(chan job, 1), results: make(chan result, 1),
		cadence: liveCadence{fps: k.FPS},
		done:    make(chan struct{}), deadline: time.Now().Add(3 * time.Second),
	}
	p.active = s
	var trace *startupTiming
	if p.trace && !p.startup.input.IsZero() {
		t := p.startup
		t.worker = time.Now()
		trace = &t
	}
	go func() {
		defer close(s.done)
		defer p.limit.release()
		defer func() {
			p.mu.Lock()
			if p.active == s {
				// A failed decoder can exit before its error is consumed.
				// No further readback requests may be sent to it.
				p.active = nil
				if p.wantPreview != nil {
					close(p.wantPreview)
					p.wantPreview = nil
				}
			}
			if s.final != nil {
				s.final.tail = nil
				s.final.ready = true
				p.queueIfReady()
			}
			p.mu.Unlock()
		}()
		n, err := startNative(ctx, k.Config, k.backend, k.device)
		if err != nil {
			s.results <- result{err: err}
			return
		}
		defer n.close()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.snapshot:
				// Handle readback independently of the output frame period.
				preview, err := n.exchange(snapshot, nil)
				p.mu.Lock()
				if p.active == s && p.wantPreview != nil {
					p.previewTime = time.Now()
					p.preview = nil
					if err == nil {
						p.preview = preview
					}
					close(p.wantPreview)
					p.wantPreview = nil
				}
				p.mu.Unlock()
			case j, ok := <-s.jobs:
				if !ok {
					s.final.capture(n, capture)
					return
				}
				r := n.process(j)
				if trace != nil && len(r.au) != 0 {
					trace.encoded = time.Now()
					r.startup, trace = trace, nil
				}
				s.results <- r // at most one outstanding job
				if r.err != nil {
					return
				}
			}
		}
	}()
	return s
}

func (n *native) process(j job) result {
	r := result{cfg: j.cfg}
	for _, f := range j.frames {
		if r.err = n.feed(f); r.err != nil {
			return r
		}
		if v := f.Video; v != nil && v.PTS >= 0 && v.PTS == v.DTS {
			r.timed, r.sample = true, v.PTS
		} else {
			r.timed = false
		}
	}
	if r.err = n.configure(j.cfg); r.err == nil {
		r.au, r.err = n.encodeTick(j.refresh)
	}
	return r
}

// Admit a worker only with a decodable input. Caller holds p.mu.
func (p *Pipeline) admit(ctx context.Context, k profile) *session {
	for len(p.pending) > 0 {
		v := p.pending[0].Video
		if v == nil || v.Keyframe {
			break
		}
		p.bytes -= len(v.Data)
		p.pending[0] = rc.Frame{}
		p.pending = p.pending[1:]
		p.stats.Drops++
	}
	if len(p.pending) == 0 || !p.limit.acquire() {
		return nil
	}
	p.stats.Starts++
	return p.startSession(ctx, k)
}

// A device can encode the status cards yet reject a particular camera codec.
// Keep only bounded compressed references until the first successful output.
func (s *session) canReplay(p *Pipeline) bool {
	return !s.replayClosed && len(s.initial)+len(p.pending) <= maxQueued && s.initialBytes+p.bytes <= maxBytes
}

// Queue a prefix of the input in decode order. Always encode the first
// independent picture by itself, even if the source delivered a burst.
func (s *session) enqueue(p *Pipeline, count int, allowReplay bool) {
	batch := p.pending[:count:count]
	size := p.bytes
	if count == len(p.pending) {
		p.pending, p.bytes = nil, 0
	} else if count == 1 {
		// Video burst. The remaining pictures still depend on this one.
		p.pending = p.pending[1:]
		p.bytes -= len(batch[0].Video.Data)
	} else {
		// Dynamic cadence holds back only the last picture.
		p.pending = []rc.Frame{p.pending[count]}
		p.bytes = len(p.pending[0].Video.Data)
	}
	if allowReplay && !s.replayClosed {
		s.initial = append(s.initial, batch...)
		s.initialBytes += size - p.bytes
	}
	s.jobs <- job{frames: batch, refresh: s.cadence.refresh(), cfg: p.cfg}
	s.inflight = true
}

// step runs under the input lock. It never blocks on worker I/O.
func (s *session) step(p *Pipeline, now time.Time, allowReplay, dynamic bool) result {
	var r result
	select {
	case r = <-s.results:
		s.inflight = false
	default:
	}
	if len(r.au) > 0 {
		s.deadline = now.Add(2 * time.Second)
	}
	// A previous profile's last in-flight picture must not re-enable
	// sparse playback before the new encoder produces its first IDR.
	s.cadence.observe(&r, dynamic && (len(r.au) == 0 || r.cfg == p.cfg))
	// A gap invalidates all subsequent deltas. Never replay a partial
	// prediction chain or restart buffering after a successful output.
	if len(r.au) > 0 || !s.canReplay(p) {
		s.replayClosed = true
		s.initial = nil
		s.initialBytes = 0
	}
	if now.After(s.deadline) {
		r.err = errors.New("media worker stalled")
	}
	if r.err != nil {
		p.stats.Failures++
		pending, size := p.pending, p.bytes
		replay := allowReplay && len(s.initial) > 0 && s.canReplay(p)
		p.invalidate()
		if replay {
			p.pending = append(s.initial, pending...)
			p.bytes = s.initialBytes + size
		}
		return r
	}
	if !s.inflight && s.cadence.due(len(p.pending) != 0) {
		count := len(p.pending)
		if s.cadence.keepLast(p.pending) {
			count--
		}
		s.enqueue(p, count, allowReplay)
	}
	return r
}

// Run keeps a single monotonically increasing 90 kHz timeline. Idle playback
// loops an immutable closed GOP. Every new source begins with an IDR.
func (p *Pipeline) Run(ctx context.Context, publish func([][]byte, int64) error) error {
	return p.RunAdaptive(ctx, Timing{}, publish)
}

// Timing controls downstream pacing and upstream measurement.
type Timing struct {
	Dynamic func() bool
	// Calibration returns the complete profile once all its automatic
	// fields are known. Bitrate stays configured.
	Calibration func() (target Config, ready bool)
	// OnCalibration runs just before the first IDR at a new profile.
	OnCalibration func(Config) error
}

// RunAdaptive checks the authenticated downstream capability independently
// for this profile. A nil callback preserves fixed-rate operation.
func (p *Pipeline) RunAdaptive(ctx context.Context, timing Timing, publish func([][]byte, int64) error) error {
	cfg, err := p.cfg.Normalize()
	if err != nil {
		return err
	}
	a, err := p.accel.Normalize()
	if err != nil {
		return err
	}
	clock, err := clockFromEnv()
	if err != nil {
		return err
	}
	k := profile{
		Config: cfg, backend: a.preferred(), device: a.Device,
		status: p.Status,
	}
	if k.backend == "software" {
		k.device = ""
	}
	fallback := func(err error) bool {
		if k.backend != "intel" || a.Fallback != "software" {
			return false
		}
		log.Printf("Intel media unavailable (%v), switching to software", err)
		k.backend, k.device = "software", ""
		p.mu.Lock()
		p.stats.Fallbacks++
		p.stats.Backend = k.backend
		p.mu.Unlock()
		return true
	}
	cards, release, err := acquire(ctx, k)
	if err != nil && ctx.Err() == nil && fallback(err) {
		cards, release, err = acquire(ctx, k)
	}
	if ctx.Err() != nil {
		if release != nil {
			release()
		}
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.cfg = cfg
	p.provisional = timing.Calibration != nil
	p.standard = cards
	p.stats.Backend = k.backend
	views := p.viewQueue()
	p.queueIfReady() // the first short session may have ended during startup
	p.mu.Unlock()
	renderCtx, cancelRender := context.WithCancel(ctx)
	var renderer sync.WaitGroup
	renderProfile := k
	var calibrate chan Config
	if timing.Calibration != nil {
		calibrate = make(chan Config, 1)
	}
	renderer.Go(func() {
		p.renderViews(renderCtx, views, calibrate, renderProfile, release, a.Fallback == "software", clock)
	})
	defer func() {
		cancelRender()
		renderer.Wait()
		p.mu.Lock()
		p.views, p.personal, p.ending, p.standard = nil, nil, nil, nil
		p.sleepSince = time.Time{}
		p.status = statusCadence{}
		p.viewEpoch, p.hasPicture = 0, false
		p.state, p.last = rc.Sleeping, rc.Frame{}
		p.mu.Unlock()
	}()
	log.Printf("media backend=%s output=%dx%d fps=%d", k.backend, cfg.Width, cfg.Height, cfg.FPS)
	var child *session
	stop := func() {
		if child != nil {
			child.stop()
			child = nil
		}
	}
	defer func() {
		p.mu.Lock()
		p.invalidate()
		p.mu.Unlock()
		stop()
	}()
	var previous rc.State
	var retry time.Time
	rate := cfg.FPS
	announced := cfg
	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()
	var timeline timeline90k
	for {
		early := false
		if timeline.started {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.ready:
				early = true
			case <-ticker.C:
			}
		}
		now := time.Now()
		if !early && timing.Calibration != nil {
			if target, ready := timing.Calibration(); ready {
				target.BitrateKbps = cfg.BitrateKbps
				if normalized, err := target.Normalize(); err != nil || normalized != target {
					log.Printf("invalid measured output %dx%d at %d fps, keeping initial profile", target.Width, target.Height, target.FPS)
					target = cfg
				}
				calibrate <- target
				timing.Calibration = nil
			}
		}
		dynamic := !early && timing.Dynamic != nil && timing.Dynamic()
		p.mu.Lock()
		if child != nil && child.epoch != p.epoch {
			// A closing decoder may finish its bounded readback while
			// the RTSP clock keeps serving cached cards. Never hold up
			// a new live session or wait indefinitely on a stuck worker.
			draining := child.final != nil && p.state != rc.Live && now.Before(child.deadline)
			select {
			case <-child.done:
				draining = false
			default:
			}
			if !draining {
				p.mu.Unlock()
				stop()
				p.mu.Lock()
			}
		}
		if k.Config != p.cfg {
			k.Config = p.cfg
			if child != nil {
				child.cadence = liveCadence{fps: k.FPS}
			}
		}
		state := p.state
		replay := k.backend == "intel" && a.Fallback == "software"
		if state == rc.Live && child == nil && !now.Before(retry) {
			child = p.admit(ctx, k)
			if child != nil {
				child.enqueue(p, 1, replay)
			}
		}
		// A wake signal only overlaps worker startup with the remaining
		// frame period. Publication and both clocks still run on ticks.
		if early {
			p.mu.Unlock()
			continue
		}
		pts := timeline.next(rate)
		dynamic = dynamic && k.FPS > 1
		if rate != k.FPS {
			rate = k.FPS
			ticker.Reset(time.Second / time.Duration(rate))
		}
		var r result
		if state == rc.Live {
			if child != nil {
				r = child.step(p, now, replay, dynamic)
				// An old job can finish after the new waking card has
				// already switched readers. Never switch them back.
				if r.cfg != announced && r.cfg != k.Config {
					r.au = nil
				}
				if r.err != nil {
					p.mu.Unlock()
					stop()
					if !fallback(r.err) {
						log.Printf("media session failed: %v", r.err)
						retry = now.Add(time.Second)
					}
					p.mu.Lock()
					state = rc.Unavailable
				}
			}
			if len(r.au) == 0 {
				switch {
				case child == nil:
					state = rc.Unavailable
				case previous != rc.Live:
					state = rc.Waking
				default:
					// A late P frame must remain adjacent to its reference. Do not
					// splice in a new GOP or duplicate a delta during a short delay.
					p.mu.Unlock()
					continue
				}
			}
		}
		if state != rc.Live {
			// Use the configuration swapped with these exact cards.
			// The renderer may have finished while a failed worker stopped.
			r.cfg = p.cfg
			r.au = p.status.next(p.cardFor(state), dynamic)
			if len(r.au) == 0 {
				p.mu.Unlock()
				continue
			}
			p.stats.CachedFrames++
		} else {
			p.status = statusCadence{}
			pts = child.cadence.timestamp(pts, r)
			p.stats.LiveFrames++
			if r.startup != nil {
				p.startup = startupTiming{}
			}
		}
		p.mu.Unlock()
		previous = state
		if r.cfg != announced && h264.IsRandomAccess(r.au) {
			if timing.OnCalibration != nil {
				if err := timing.OnCalibration(r.cfg); err != nil {
					return err
				}
			}
			announced = r.cfg
		}
		if err := publish(r.au, pts); err != nil {
			return err
		}
		if r.startup != nil && state == rc.Live {
			r.startup.report(k.Config, p.Stats())
		}
	}
}
