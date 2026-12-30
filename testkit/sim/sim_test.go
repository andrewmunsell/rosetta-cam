package sim_test

import (
	"bytes"
	"context"
	"image/jpeg"
	"testing"
	"testing/synctest"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

func TestCameraEventFeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("Yard", sim.CameraConfig{})
		if err := c.Motion(true); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := make(chan rc.Event, 8)
		go c.Watch(ctx, func(e rc.Event) { events <- e })
		<-c.Ready()
		if err := c.Available(true); err != nil {
			t.Fatal(err)
		}
		if err := c.Motion(false); err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]bool)
		for i, kind := range []rc.EventKind{rc.Offline, rc.Motion, rc.Available, rc.Motion} {
			e := <-events
			if e.Kind != kind || e.Active != (i == 1 || i == 2) || e.ID == "" || seen[e.ID] || e.At.IsZero() {
				t.Errorf("event %d = %+v", i, e)
			}
			seen[e.ID] = true
		}
		if c.Stats().Starts != 0 {
			t.Fatal("watching events opened a stream")
		}
	})
}

func TestClipGeneratedOncePerUnstalledSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := sim.NewCamera("Yard", sim.CameraConfig{
			Clip: func(context.Context) ([]rc.VideoPacket, error) {
				calls++
				return []rc.VideoPacket{{Codec: rc.CodecH264, Data: []byte{byte(calls)}, Keyframe: true}}, nil
			},
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for session := 1; session <= 2; session++ {
			c.Stall(true)
			done := make(chan error, 1)
			frames := make(chan rc.Frame, 4)
			go func() { done <- c.Stream(ctx, rc.AllowWake, func(f rc.Frame) { frames <- f }) }()
			time.Sleep(time.Second)
			synctest.Wait()
			if calls != session-1 || len(frames) != 0 {
				t.Fatal("generated a clip while stalled")
			}
			c.Stall(false)
			for i := range 2 {
				v := (<-frames).Video
				if v == nil || v.PTS != time.Duration(i)*100*time.Millisecond || v.Data[0] != byte(session) {
					t.Fatalf("unexpected frame %d in session %d", i, session)
				}
			}
			c.Drop()
			if err := <-done; err != rc.ErrUnavailable || calls != session {
				t.Fatalf("drop returned %v after %d generations", err, calls)
			}
		}
	})
}

func TestSelfWakeCamera(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("Door", sim.CameraConfig{SelfWakeOnly: true})
		ctx := t.Context()
		if c.Capabilities().RemoteWake || c.Stream(ctx, rc.AllowWake, nil) != rc.ErrUnsupported {
			t.Fatal("self-wake camera accepted remote wake")
		}
		if c.Stream(ctx, rc.AttachOnly, nil) != rc.ErrUnavailable {
			t.Fatal("attach succeeded while asleep")
		}
		if err := c.Available(true); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.Stream(ctx, rc.AttachOnly, func(_ rc.Frame) {}) }()
		synctest.Wait()
		if c.Stream(ctx, rc.AttachOnly, nil) != rc.ErrBusy {
			t.Fatal("double pull accepted")
		}
		if err := c.Available(false); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != rc.ErrUnavailable {
			t.Fatalf("stream returned %v", err)
		}
		if got := c.Stats(); got != (sim.CameraStats{Frames: 1, Attaches: 1, Starts: 1, Stops: 1}) {
			t.Errorf("unexpected counters %+v", got)
		}
	})
}

func TestRemoteWakeVideoAndFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := sim.NewCamera("Drive", sim.CameraConfig{Latency: time.Second, Interval: 100 * time.Millisecond})
		start := time.Now()
		done := make(chan error, 1)
		frames := make(chan rc.Frame, 8)
		run := func(ctx context.Context) { done <- c.Stream(ctx, rc.AllowWake, func(f rc.Frame) { frames <- f }) }
		go run(t.Context())
		first := <-frames
		if d := time.Since(start); d != time.Second {
			t.Fatalf("first frame delay %v", d)
		}
		if _, err := jpeg.Decode(bytes.NewReader(first.JPEG)); err != nil {
			t.Fatal(err)
		}
		c.Stall(true)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if c.Stats().Frames != 1 || !c.Stats().Active {
			t.Fatal("stall did not pause the stream")
		}
		c.Stall(false)
		second := <-frames
		if bytes.Equal(first.JPEG, second.JPEG) {
			t.Fatal("video is static")
		}
		c.Drop()
		c.Drop()
		if err := <-done; err != rc.ErrUnavailable {
			t.Fatalf("drop returned %v", err)
		}
		go run(t.Context())
		synctest.Wait()
		if err := c.Offline(true); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != rc.ErrUnavailable {
			t.Fatalf("offline returned %v", err)
		}
		if c.Stream(t.Context(), rc.AllowWake, nil) != rc.ErrUnavailable {
			t.Fatal("offline camera started streaming")
		}
		if err := c.Offline(false); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go run(ctx)
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatalf("cancel returned %v", err)
		}
		if got := c.Stats(); got != (sim.CameraStats{Starts: 3, Stops: 3, Wakes: 3, Frames: 2}) {
			t.Errorf("unexpected counters %+v", got)
		}
	})
}

type recorderPort struct {
	updates  chan rc.Update
	requests []rc.Demand
}

func (p *recorderPort) Next(ctx context.Context) (rc.Update, error) {
	select {
	case u := <-p.updates:
		return u, nil
	case <-ctx.Done():
		return rc.Update{}, ctx.Err()
	}
}
func (p *recorderPort) Request(d rc.Demand) error {
	p.requests = append(p.requests, d)
	return rc.ErrDenied
}
func (p *recorderPort) Snapshot(camera string) (rc.Update, error) {
	return rc.Update{Camera: camera, State: rc.Sleeping}, nil
}

func TestRecorder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := sim.NewRecorder(3)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		port := &recorderPort{updates: make(chan rc.Update)}
		obs := r.Observations()
		go r.Run(ctx, port)
		<-r.Ready()
		// Fill the optional observation queue without blocking recording.
		for i := 1; i <= 100; i++ {
			port.updates <- rc.Update{Camera: "yard", Sequence: uint64(i), Frame: rc.Frame{JPEG: []byte{byte(i)}}}
		}
		port.updates <- rc.Update{Camera: "garage", Sequence: 1}
		synctest.Wait()
		if got := <-obs; got.Sequence != 1 {
			t.Fatal("missing initial observation")
		}
		if r.Frames("yard") != 100 || r.Frames("garage") != 0 {
			t.Fatal("unexpected frame counts")
		}
		h := r.History("yard")
		if len(h) != 3 || h[0].Sequence != 98 || h[2].Sequence != 100 {
			t.Fatalf("unexpected retained updates %+v", h)
		}
		if u, ok := r.Latest("garage"); !ok || u.Sequence != 1 {
			t.Fatal("missing garage update")
		}
		if _, ok := r.Latest("unknown"); ok {
			t.Fatal("unknown camera has an update")
		}
		if u, err := r.Snapshot("garage"); err != nil || u.State != rc.Sleeping || len(port.requests) != 0 {
			t.Fatal("passive snapshot failed")
		}
		d := rc.Demand{Camera: "yard", Session: "reader", Action: rc.Start, TTL: time.Second}
		if err := r.Request(d); err != rc.ErrDenied || len(port.requests) != 1 || port.requests[0] != d {
			t.Fatal("did not relay request and result")
		}
		cancel()
		synctest.Wait()
		if err := r.Request(d); err != rc.ErrClosed {
			t.Fatal("request survived disconnect")
		}
	})
}
