package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
)

func requireWorker(t *testing.T) string {
	t.Helper()
	name, err := exec.LookPath("rosetta-media")
	if err != nil {
		if os.Getenv("ROSETTA_MEDIA_TEST") == "1" {
			t.Fatal(err)
		}
		t.Skip("use make test to include native media tests")
	}
	return name
}

var small = Config{320, 180, 10, 750}

func TestSharedClips(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	k := profile{Config: small, backend: "software"}
	a, release, err := acquire(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	b, releaseB, err := acquire(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	release()
	for _, state := range []rc.State{rc.Sleeping, rc.Waking, rc.Unavailable} {
		if a[state] != b[state] || a[state].fps() != small.FPS || len(a[state][1].loop) != small.FPS {
			t.Fatalf("missing shared GOP for %s", state)
		}
	}
	named := k
	named.status.CameraName = "Porch"
	porch, drop, err := acquire(ctx, named)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	for state, card := range porch {
		if bytes.Equal(card[0].jpeg, a[state][0].jpeg) {
			t.Fatalf("named %s reused unnamed artwork", state)
		}
	}
	releaseB()
	cache.Lock()
	defer cache.Unlock()
	if cache.byProfile[k] != nil {
		t.Fatal("profile retained after final release")
	}
}

func TestCachedLoopAndFallback(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	accel := Acceleration{Backend: "intel", Device: "/dev/dri/renderD9999"}
	strict := NewPipeline(small, accel, nil)
	if err := strict.Run(ctx, nil); err == nil || !strings.Contains(err.Error(), "intel") || strict.Stats().Fallbacks != 0 {
		t.Fatalf("strict mode: %v", err)
	}
	accel.Fallback = "software"
	p := NewPipeline(small, accel, nil)
	var first [][]byte
	stop := errors.New("end")
	count := 0
	err := p.Run(ctx, func(au [][]byte, pts int64) error {
		if pts != int64(count*9000) {
			t.Fatalf("unexpected cached PTS %d", pts)
		}
		if count < 2*small.FPS {
			first = append(first, bytes.Join(au, nil))
		} else if !bytes.Equal(first[count%(2*small.FPS)], bytes.Join(au, nil)) {
			t.Fatal("GOP changed on repeat")
		}
		count++
		if count == small.FPS*4 {
			return stop
		}
		return nil
	})
	if s := p.Stats(); err != stop || s.Backend != "software" || s.Starts != 0 || s.CachedFrames != 40 || s.Fallbacks != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestRecoveryAndSlotRelease(t *testing.T) {
	requireWorker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	limit, _ := NewLimiter(1)
	p := NewPipeline(small, Acceleration{}, limit)
	if !limit.acquire() {
		t.Fatal("slot unavailable")
	}
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: []byte("invalid")}})
	sleep := picture.Slate("Camera sleeping")
	ended := false
	err := p.Run(ctx, func(_ [][]byte, _ int64) error {
		s := p.Stats()
		switch {
		case s.CachedFrames == 1:
			if s.Starts != 0 {
				t.Fatal("ignored exhausted limit")
			}
			limit.release()
		case s.Failures == 1 && s.LiveFrames == 0:
			p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: picture.Live("demo", 1)}})
		case s.LiveFrames > 0:
			if !ended {
				p.Submit(rc.Update{State: rc.Sleeping, Frame: rc.Frame{JPEG: sleep}})
				ended = true
			} else if p.status.card != nil && p.status.card != p.standard[rc.Sleeping] {
				if !limit.acquire() {
					t.Fatal("live worker retained on sleep")
				}
				limit.release()
				cancel()
			}
		}
		return nil
	})
	if s := p.Stats(); !errors.Is(err, context.Canceled) || s.Starts != 2 || s.Failures != 1 || s.LiveFrames == 0 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSoftwareReplayAfterDeviceFailure(t *testing.T) {
	exe := requireWorker(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	clip, err := encoded.Generate(ctx, rc.CodecH264, 320, 180, 10, 170)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// Emulate a driver that supports slate encoding, but rejects live decode.
	// The real software worker must recover from a single buffered IDR.
	script := `#!/bin/sh
if [ "$5" = intel ]; then
  if [ -f "` + dir + `/ready" ]; then exit 1; fi
  touch "` + dir + `/ready"
fi
exec "` + exe + `" "$1" "$2" "$3" "$4" software -
`
	if err := os.WriteFile(filepath.Join(dir, "rosetta-media"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	p := NewPipeline(small, Acceleration{Backend: "intel", Fallback: "software"}, nil)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &clip[0]}})
	err = p.Run(ctx, func(_ [][]byte, _ int64) error {
		if p.Stats().LiveFrames > 0 {
			if len(p.Snapshot()) == 0 {
				t.Fatal("missing preview")
			}
			cancel()
		}
		return nil
	})
	if s := p.Stats(); !errors.Is(err, context.Canceled) || s.Fallbacks != 1 || s.LiveFrames == 0 || s.Backend != "software" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestBoundedInput(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	for i := range maxQueued + 1 {
		v := rc.VideoPacket{Sequence: uint64(i + 1), Codec: rc.CodecH264, Data: []byte{1}}
		p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &v}})
	}
	if len(p.pending) != 1 || p.Stats().Drops != maxQueued {
		t.Fatal("queue did not shed stale frames")
	}
	if s := p.admit(t.Context(), profile{}); s != nil {
		t.Fatal("started from inter picture")
	}
}

func TestReplayBounds(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: []byte("preview")}})
	if p.bytes != len("preview") {
		t.Fatal("JPEG missing from byte budget")
	}
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: []byte("preview"), Video: &rc.VideoPacket{
		Sequence: 1, Keyframe: true, Data: []byte("key"),
	}}})
	if p.bytes != 3 || len(p.pending[0].JPEG) != 0 || string(p.Snapshot()) != "preview" {
		t.Fatal("unexpected preview retention")
	}
	s := session{jobs: make(chan job, 1), results: make(chan result, 1), deadline: time.Now().Add(time.Minute)}
	s.step(p, time.Now(), true, false)
	<-s.jobs
	if len(s.initial) != 1 {
		t.Fatal("missing initial keyframe")
	}
	p.pending = make([]rc.Frame, maxQueued)
	s.results <- result{}
	s.step(p, time.Now(), true, false)
	<-s.jobs
	p.pending = []rc.Frame{{Video: &rc.VideoPacket{Data: []byte("delta")}}}
	s.results <- result{}
	s.step(p, time.Now(), true, false)
	if len(s.initial) != 0 || s.canReplay(p) {
		t.Fatal("replay allowed after loss of a reference")
	}
}

func TestStatusSnapshotsFollowOutput(t *testing.T) {
	for _, cfg := range []Config{small, {Width: 640, Height: 360}, {Width: 1280, Height: 720}} {
		p := NewPipeline(cfg, Acceleration{}, nil)
		for _, state := range []rc.State{rc.Sleeping, rc.Waking, rc.Unavailable, rc.Sleeping} {
			p.Submit(rc.Update{State: state, Frame: rc.Frame{JPEG: []byte("unused")}})
			if p.cardJPEG != nil {
				t.Fatal("premature status snapshot")
			}
			got := p.Snapshot()
			if !bytes.Equal(got, picture.SlateAt(statusLabels[state], cfg.Width, cfg.Height)) {
				t.Fatalf("incorrect %s snapshot at %dx%d", state, cfg.Width, cfg.Height)
			}
			p.Submit(rc.Update{State: state, Frame: rc.Frame{JPEG: []byte("unused")}})
			if &got[0] != &p.Snapshot()[0] {
				t.Fatal("duplicate render for same state")
			}
		}
	}
}

func TestInterruptedSnapshotUsesCurrentProfile(t *testing.T) {
	p := NewPipeline(small, Acceleration{}, nil)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{Video: &rc.VideoPacket{}}})
	s := &session{snapshot: make(chan struct{}, 1), jobs: make(chan job, 1)}
	p.active = s
	result := make(chan []byte, 1)
	go func() { result <- p.Snapshot() }()
	select {
	case <-s.snapshot:
	case <-time.After(time.Second):
		t.Fatal("no preview request")
	}
	p.Submit(rc.Update{State: rc.Sleeping})
	if !bytes.Equal(<-result, picture.SlateAt("Camera sleeping", small.Width, small.Height)) {
		t.Fatal("interrupted preview did not return the current profile's sleeping card")
	}
}

func TestCloseDropsLiveFrame(t *testing.T) {
	requireWorker(t)
	p := NewPipeline(small, Acceleration{}, nil)
	p.Submit(rc.Update{State: rc.Live, Frame: rc.Frame{JPEG: picture.Live("yard", 33)}})
	end := errors.New("closed")
	if err := p.Run(t.Context(), func(_ [][]byte, _ int64) error { return end }); !errors.Is(err, end) {
		t.Fatal(err)
	}
	if p.last.JPEG != nil || !bytes.Equal(p.Snapshot(), picture.SlateAt("Camera sleeping", small.Width, small.Height)) {
		t.Fatal("closed pipeline kept a live picture")
	}
}
