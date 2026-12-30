package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/config"
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

// Report runtime failures immediately. The core detaches the failed
// recorder and returns its error with the recorder's ID on Close.
type service struct {
	rc.RecorderAdapter
	failed func(ready bool)
}

func (r service) Ready() <-chan struct{} {
	if adapter, ok := r.RecorderAdapter.(interface{ Ready() <-chan struct{} }); ok {
		return adapter.Ready()
	}
	return nil
}

// The proxy checks these preferences on the configured service at startup.
// A recorder without a preference keeps the default delivery behavior.
func (r service) MeasureStream(camera, quality string) rc.MeasurementRequest {
	if adapter, ok := r.RecorderAdapter.(rc.MeasurementPreference); ok {
		return adapter.MeasureStream(camera, quality)
	}
	return 0
}

func (r service) StatusChangesOnly() bool {
	adapter, ok := r.RecorderAdapter.(rc.StatusPreference)
	return ok && adapter.StatusChangesOnly()
}

func (r service) Run(ctx context.Context, port rc.RecorderPort) error {
	err := r.RecorderAdapter.Run(ctx, port)
	if err != nil && ctx.Err() == nil {
		select {
		case <-r.Ready():
			r.failed(true)
		default:
			r.failed(false)
		}
	}
	return err
}

// Unlike the built-in demonstration, configured runs have no fixed camera
// names or expected wake counts. Report observations from each simulator.
func runPlan(ctx context.Context, out io.Writer, plan *config.Plan, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg := plan.Config
	ids := slices.Sorted(maps.Keys(cfg.Cameras))
	if dir != "" {
		if plan.Simulation.Duration <= 0 {
			return errors.New("-out requires a positive simulation.duration")
		}
		if _, exists := cfg.Recorders["cli-capture"]; exists {
			return errors.New("-out needs the recorder name cli-capture")
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		for id, r := range cfg.Recorders {
			if dest, ok := r.Adapter.(config.CaptureDir); ok && string(dest) == abs {
				return fmt.Errorf("-out is also used by recorders.%s.capture.directory", id)
			}
		}
		if err := addCapture(cfg, "cli-capture", dir, ids); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	var workers sync.WaitGroup
	var output sync.Mutex
	remaining := 0 // non-simulator outputs, protected by output once the proxy starts
	for id, binding := range cfg.Recorders {
		rec, ok := binding.Adapter.(*sim.Recorder)
		if !ok {
			if device, ok := binding.Adapter.(*virtualcam.Device); ok {
				output.Lock()
				fmt.Fprintf(out, "%s configured for %s and %s (dynamicTiming=%s)\n", id, device.DeviceURL(), device.StreamURL(), device.DynamicTiming())
				output.Unlock()
			}
			remaining++
			wrapped := service{binding.Adapter, func(ready bool) {
				output.Lock()
				defer output.Unlock()
				remaining--
				if !ready || plan.Simulation.Duration > 0 || remaining == 0 {
					cancel()
					return
				}
				fmt.Fprintf(out, "recorder=%s unavailable, %d other output(s) still running\n", id, remaining)
			}}
			// Preserve the private artwork input only for capable recorders.
			if renderer, ok := binding.Adapter.(rc.BackgroundRenderer); ok {
				binding.Adapter = struct {
					service
					rc.BackgroundRenderer
				}{wrapped, renderer}
			} else {
				binding.Adapter = wrapped
			}
			cfg.Recorders[id] = binding
			continue
		}
		updates := rec.Observations()
		workers.Go(func() {
			last := make(map[string]rc.Update)
			for {
				select {
				case <-ctx.Done():
					return
				case u := <-updates:
					prev := last[u.Camera]
					if prev.State == u.State && prev.Motion == u.Motion && prev.Fault == u.Fault {
						continue
					}
					last[u.Camera] = u
					output.Lock()
					fmt.Fprintf(out, "%5.2fs  %s/%s  %s motion=%t", u.At.Sub(start).Seconds(), id, u.Camera, u.State, u.Motion)
					if u.Fault != "" {
						fmt.Fprintf(out, " fault=%s", u.Fault)
					}
					fmt.Fprintln(out)
					output.Unlock()
				}
			}
		})
	}
	proxy, err := rc.Open(ctx, cfg)
	if err == nil {
		err = plan.Simulation.Play(ctx, cfg)
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			err = nil
		}
		err = errors.Join(err, proxy.Close())
	}
	cancel()
	workers.Wait()
	if err != nil {
		return err
	}
	for _, id := range ids {
		c, ok := cfg.Cameras[id].Adapter.(*sim.Camera)
		if !ok {
			continue
		}
		s := c.Stats()
		fmt.Fprintf(out, "%s: wakes=%d attaches=%d frames=%d\n", id, s.Wakes, s.Attaches, s.Frames)
	}
	return nil
}
