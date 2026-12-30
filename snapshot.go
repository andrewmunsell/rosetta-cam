package rosettacam

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type snapshotSchedule struct {
	rules  []cron.Schedule
	next   time.Time
	cancel context.CancelFunc // holds the hub until the private pull returns
}

func parseSchedule(expressions []string) (snapshotSchedule, error) {
	var s snapshotSchedule
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	for i, expr := range expressions {
		if len(strings.Fields(expr)) != 5 || strings.ContainsAny(expr, "=@") {
			return s, fmt.Errorf("entry %d requires five cron fields", i+1)
		}
		rule, err := parser.Parse(expr)
		if err != nil {
			return s, fmt.Errorf("entry %d: %w", i+1, err)
		}
		s.rules = append(s.rules, rule)
	}
	return s, nil
}

// Always advance all rules past the same instant. Overlaps cause one pull.
func (s *snapshotSchedule) advance(now time.Time) {
	s.next = time.Time{}
	for _, rule := range s.rules {
		if next := rule.Next(now); !next.IsZero() && (s.next.IsZero() || next.Before(s.next)) {
			s.next = next
		}
	}
}

// Runs under the proxy lock, after ordinary demand has claimed its slots.
// Cameras due together on one hub can take turns within the scheduled
// minute. Never catch up a missed slot after an outage or a real stream.
func (p *Proxy) scheduledSnapshot(id string, c *source, now time.Time, busy map[string]*source) {
	s := &c.snapshots
	late := now.Sub(s.next) >= time.Minute
	eligible := !late && !c.offline && c.blocked == "" && c.cancel == nil && s.cancel == nil &&
		!c.wanted(now) && !now.Before(c.coolUntil) && !now.Before(c.alarmUntil)
	other := busy[c.Group]
	if eligible && other != nil && other.snapshots.cancel != nil {
		return
	}
	s.advance(now)
	if !eligible || other != nil {
		return
	}
	var outputs []*port
	for _, port := range p.ports {
		if port.cameras[id] != nil && port.background != nil {
			outputs = append(outputs, port)
		}
	}
	if len(outputs) == 0 {
		return
	}
	if c.Group != "" {
		busy[c.Group] = c
	}
	ctx, cancel := context.WithTimeout(p.ctx, min(p.policy.FirstFrameTimeout, p.policy.MaxLive))
	s.cancel = cancel
	samples := newStreamSamples(c.tracks)
	p.wg.Go(func() {
		still, err := c.Adapter.(SnapshotCameraAdapter).CaptureSnapshot(ctx, samples)
		still, ok := stillPicture(still)
		p.mu.Lock()
		s.cancel = nil
		valid := ctx.Err() == nil && err == nil && ok
		cancel()
		if valid {
			samples.apply(c.tracks)
		}
		p.reconcile(time.Now(), false)
		p.mu.Unlock()
		if !valid {
			return
		}
		// Only stream metadata reaches the normal update queue. The
		// private picture goes exclusively to background renderers.
		for _, output := range outputs {
			select {
			case <-output.closed:
				continue
			default:
			}
			if err := output.background.RefreshBackground(p.ctx, id, now, cloneFrame(still)); err != nil && p.ctx.Err() == nil {
				log.Printf("camera=%s background refresh failed", id)
			}
		}
	})
}
