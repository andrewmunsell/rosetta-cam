package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/picture"
	"rosettacam/testkit/encoded"
)

// ROSETTA_MEDIA_LOAD=1 go test -count=1 -v -run '^TestMediaLoad$' ./internal/media
// Set ROSETTA_INTEL_TEST=/dev/dri/renderD128 for strict Intel operation.
// Run in isolation: getrusage includes the test process and all reaped children.
func TestMediaLoad(t *testing.T) {
	if os.Getenv("ROSETTA_MEDIA_LOAD") != "1" {
		t.Skip("set ROSETTA_MEDIA_LOAD=1 to measure 1, 4, 8 and 16 concurrent pipelines")
	}
	accel := Acceleration{Backend: "software"}
	if device := os.Getenv("ROSETTA_INTEL_TEST"); device != "" {
		accel = Acceleration{Backend: "intel", Device: device, Fallback: "disabled"}
	}
	cfg := Config{Width: 1280, Height: 720, FPS: 10, BitrateKbps: 1500}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	clip, err := encoded.Generate(ctx, rc.CodecH265, cfg.Width, cfg.Height, cfg.FPS, 150)
	if err != nil {
		t.Fatal(err)
	}
	for _, fps := range []int{50, 60} {
		t.Run(fmt.Sprintf("live-%dfps", fps), func(t *testing.T) {
			fast := cfg
			fast.FPS = fps
			input, err := encoded.Generate(t.Context(), rc.CodecH265, fast.Width, fast.Height, fps, 150)
			if err != nil {
				t.Fatal(err)
			}
			measureLoad(t, fast, accel, rc.Live, 2, input)
		})
	}
	for _, n := range []int{1, 4, 8, 16} {
		for _, state := range []rc.State{rc.Sleeping, rc.Live} {
			t.Run(fmt.Sprintf("%s-%d", state, n), func(t *testing.T) {
				measureLoad(t, cfg, accel, state, n, clip)
			})
		}
	}
}

func measureLoad(t *testing.T, cfg Config, accel Acceleration, state rc.State, n int, clip []rc.VideoPacket) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var wg sync.WaitGroup
	stop := func() { cancel(); wg.Wait() }
	defer stop()

	runtime.GC()
	var pipelines []*Pipeline
	for range n {
		pipelines = append(pipelines, NewPipeline(cfg, accel, nil))
	}
	idle := picture.Slate("Camera sleeping")
	var published atomic.Uint64
	fail := make(chan error, n)
	cpu, children := loadCPU(t)
	start := time.Now()
	for _, p := range pipelines {
		wg.Go(func() {
			err := p.Run(ctx, func(au [][]byte, _ int64) error {
				var size uint64
				for _, nal := range au {
					size += uint64(len(nal))
				}
				published.Add(size)
				return nil
			})
			if ctx.Err() == nil {
				fail <- err
			}
		})
	}
	// A synchronized burst of compressed packets each tick exercises the
	// worker queues. The fixture and the sleeping JPEG are immutable.
	wg.Go(func() {
		period := time.Second / time.Duration(cfg.FPS)
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for i := 0; ; i++ {
			seq := uint64(i + 1)
			frame := rc.Frame{JPEG: idle}
			if state == rc.Live {
				pkt := clip[i%len(clip)]
				pkt.PTS, pkt.DTS, pkt.Sequence = time.Duration(i)*period, time.Duration(i)*period, seq
				frame = rc.Frame{Video: &pkt}
			}
			for _, p := range pipelines {
				p.Submit(rc.Update{State: state, Sequence: seq, At: time.Now(), Frame: frame})
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})

	count := func(s Stats) uint64 {
		if state == rc.Live {
			return s.LiveFrames
		}
		return s.CachedFrames
	}
	baseline := make([]uint64, n)
	ready := time.NewTicker(10 * time.Millisecond)
	defer ready.Stop()
	for {
		all := true
		for i, p := range pipelines {
			baseline[i] = count(p.Stats())
			all = all && baseline[i] > 0
		}
		if all {
			break
		}
		select {
		case err := <-fail:
			t.Fatalf("pipeline exited before first output: %v", err)
		case <-ctx.Done():
			t.Fatalf("waiting for %s output on every camera, counts %v", state, baseline)
		case <-ready.C:
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	initialBytes := published.Load()
	warm := time.Now()
	select {
	case err := <-fail:
		t.Fatalf("pipeline exited during measurement: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(2 * time.Second):
	}
	window := time.Since(warm).Seconds()
	mbps := float64(published.Load()-initialBytes) * 8 / 1e6 / window
	var total, drops uint64
	minimum := ^uint64(0)
	for i, p := range pipelines {
		s := p.Stats()
		delta := count(s) - baseline[i]
		if delta == 0 || s.Failures != 0 || s.Fallbacks != 0 || s.Backend != accel.Backend || (s.Starts > 0) != (state == rc.Live) {
			t.Errorf("unexpected camera %d result: %d new frames, %+v", i, delta, s)
		}
		minimum = min(minimum, delta)
		total += delta
		drops += s.Drops
	}
	runtime.ReadMemStats(&after)
	// Child CPU becomes visible after Wait. Exclude fixture creation, include
	// startup and teardown. 100% means one fully utilized logical core.
	rss := loadRSS(ctx)
	stop()
	wall := time.Since(start)
	end, kids := loadCPU(t)
	t.Logf("%s 720p%d %s x%d: all ready %v, %.1f aggregate fps (min %.1f per camera), %.2f Mbps, %d drops, %.1f MiB Go heap, %.1f MiB/s allocated, %s, CPU over %v: parent %.1f%% children %.1f%%",
		accel.Backend, cfg.FPS, state, n, warm.Sub(start).Round(time.Millisecond), float64(total)/window, float64(minimum)/window, mbps, drops,
		float64(after.HeapAlloc)/(1<<20), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20)/window, rss,
		wall.Round(time.Millisecond), 100*float64(end-cpu)/float64(wall), 100*float64(kids-children)/float64(wall))
}

func loadCPU(t *testing.T) (time.Duration, time.Duration) {
	read := func(who int) time.Duration {
		var u syscall.Rusage
		if err := syscall.Getrusage(who, &u); err != nil {
			t.Fatal(err)
		}
		return time.Duration(u.Utime.Nano() + u.Stime.Nano())
	}
	return read(syscall.RUSAGE_SELF), read(syscall.RUSAGE_CHILDREN)
}

// Point-in-time RSS (shared pages may be counted more than once). The test
// also reports Go heap on systems without a compatible ps implementation.
func loadRSS(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,rss=")
	raw, err := cmd.Output()
	if err != nil {
		return "RSS n/a"
	}
	var own, child int
	for line := range strings.Lines(string(raw)) {
		parts := strings.Fields(line)
		if len(parts) != 3 {
			continue
		}
		pid, _ := strconv.Atoi(parts[0])
		ppid, _ := strconv.Atoi(parts[1])
		kib, _ := strconv.Atoi(parts[2])
		switch {
		case pid == os.Getpid():
			own = kib
		case ppid == os.Getpid() && pid != cmd.Process.Pid:
			child += kib
		}
	}
	if own == 0 {
		return "RSS n/a"
	}
	return fmt.Sprintf("RSS MiB parent %.1f children %.1f", float64(own)/1024, float64(child)/1024)
}
