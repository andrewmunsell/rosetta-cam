package rosettacam

import (
	"context"
	"testing"
	"time"
)

type tickRecorder struct{}

func (tickRecorder) Run(context.Context, RecorderPort) error { return nil }

type selectiveRecorder struct {
	tickRecorder
	changesOnly bool
}

func (r selectiveRecorder) StatusChangesOnly() bool { return r.changesOnly }

func TestStatusTickPreference(t *testing.T) {
	c := &source{tracks: make(map[string]*track)}
	c.addTrack("yard", DefaultQuality)
	c.addTrack("yard", "low")
	p := &Proxy{ctx: t.Context(), cameras: map[string]*source{"yard": c}, ports: make(map[string]*port)}
	for id, adapter := range map[string]RecorderAdapter{
		"default": tickRecorder{},
		"ticks":   selectiveRecorder{},
		"changes": selectiveRecorder{changesOnly: true},
	} {
		p.ports[id] = newPort(p, id, Recorder{Adapter: adapter, Cameras: []string{"yard"}, Qualities: c.qualities})
	}

	// Inspect the queues before Next allocates a private copy for the reader.
	now := time.Unix(1, 0)
	publish := func(input *track, state State, fault string, repeat bool) {
		t.Helper()
		now = now.Add(100 * time.Millisecond)
		p.publish(c, input, state, fault, now, policyTick)
		for id, port := range p.ports {
			if repeat && id == "changes" {
				if len(port.queue) != 0 {
					t.Fatalf("queued duplicate %s tick", state)
				}
				continue
			}
			if len(port.queue) != 1 {
				t.Fatalf("%s: missing %s update for %s", id, state, input.latest.Quality)
			}
			u, err := port.Next(t.Context())
			if err != nil || u.Sequence != c.sequence || u.At != now || u.Quality != input.latest.Quality ||
				u.Motion != now.Before(c.alarmUntil) || u.Fault != fault || u.State != state || u.SourceFPS != input.latest.SourceFPS {
				t.Fatalf("%s: incorrect %s update (%v)", id, state, err)
			}
		}
	}
	main, low := c.primary(), c.tracks["low"]
	publish(main, Sleeping, "", false)
	publish(low, Sleeping, "", false)
	publish(low, Sleeping, "", true)
	publish(main, Sleeping, "", true)
	if u, err := p.ports["changes"].Snapshot("yard"); err != nil || u.At != now || u.Sequence != c.sequence {
		t.Fatal("skipping duplicate delivery made the snapshot stale")
	}
	main.rate = &rateMeter{fps: 15}
	publish(main, Sleeping, "", false)
	publish(main, Sleeping, "", true)
	c.alarmUntil = now.Add(time.Minute)
	publish(main, Sleeping, "", false)
	publish(main, Waking, "waiting", false)
	publish(main, Waking, "waiting", true)
	publish(main, Waking, "", false)
	main.frame = slates()[Live]
	publish(main, Live, "", false)
	publish(main, Live, "", true) // only recorders on the policy clock repeat the JPEG
	for seq := uint64(1); seq <= 2; seq++ {
		main.frame.Video = &VideoPacket{Sequence: seq}
		publish(main, Live, "", false)
	}
	main.frame = Frame{}
	publish(main, Unavailable, "stalled", false)
	publish(main, Unavailable, "stalled", true)
	c.alarmUntil = time.Time{}
	publish(main, Unavailable, "stalled", false)
	publish(main, Sleeping, "", false)
	p.detach(p.ports["changes"])
	if main.selfClocked != 0 || low.selfClocked != 0 {
		t.Fatal("detached recorder left JPEG delivery enabled")
	}
}
