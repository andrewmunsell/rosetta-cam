package virtualcam

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	rc "rosettacam"
	"rosettacam/internal/discovery"
	"rosettacam/internal/media"
	"rosettacam/internal/onvif"
	"rosettacam/internal/rtsp"
)

var _ rc.RecorderAdapter = (*Device)(nil)
var _ rc.BackgroundRenderer = (*Device)(nil)

// RefreshBackground decodes once for all profiles. This private input
// bypasses live submission and ONVIF motion completely.
func (d *Device) RefreshBackground(ctx context.Context, camera string, capturedAt time.Time, still rc.Frame) error {
	if camera != d.camera {
		return rc.ErrDenied
	}
	select {
	case <-d.ready:
	default:
		return rc.ErrUnavailable
	}
	data, err := media.BackgroundJPEG(ctx, still, d.cfg.Acceleration)
	if err != nil {
		return err
	}
	for _, pipeline := range d.pipelines {
		pipeline.RefreshBackground(capturedAt, data)
	}
	return nil
}

// Run binds both ports before serving either. Credentials are read only at
// startup and are never placed in endpoint URLs or encoder arguments.
func (d *Device) Run(ctx context.Context, port rc.RecorderPort) error {
	secret, err := password(d.cfg.PasswordFile)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("rosetta-media"); err != nil {
		return fmt.Errorf("H.264 encoder: %w", err)
	}
	listen := net.ListenConfig{}
	ctl, err := listen.Listen(ctx, "tcp4", hostPort(d.cfg.ListenHost, d.cfg.ONVIFPort))
	if err != nil {
		return fmt.Errorf("ONVIF: %w", err)
	}
	defer ctl.Close()
	video, err := listen.Listen(ctx, "tcp4", hostPort(d.cfg.ListenHost, d.cfg.RTSPPort))
	if err != nil {
		return fmt.Errorf("RTSP: %w", err)
	}
	defer video.Close()
	return d.serve(ctx, port, secret, ctl, video)
}

func (d *Device) serve(parent context.Context, port rc.RecorderPort, secret string, ctl, video net.Listener) error {
	first, err := port.Snapshot(d.camera)
	if err != nil {
		return err
	}
	cfg := d.cfg
	paths := make([]string, len(d.profiles))
	profiles := make([]onvif.Profile, len(d.profiles))
	pipelines := make([]*media.Pipeline, len(d.profiles))
	// Measurements belong to an input, overrides to an output. Publish
	// the complete sample together, including from private video pulls.
	type input struct {
		observed atomic.Pointer[Video]
		outputs  []*media.Pipeline
	}
	byQuality := make(map[string]*input)
	for i, p := range d.profiles {
		pipeline := media.NewPipeline(p.Video, cfg.Acceleration, cfg.Limiter)
		pipeline.Status = media.StatusOptions{CameraName: d.StatusCameraName(), DisableActivityIndicator: cfg.DisableActivityIndicator}
		paths[i] = "/" + d.camera + p.suffix
		pipelines[i] = pipeline
		source := byQuality[p.SourceQuality]
		if source == nil {
			source = &input{}
			byQuality[p.SourceQuality] = source
		}
		source.outputs = append(source.outputs, pipeline)
		profiles[i] = onvif.Profile{
			Token: p.token, Name: p.name, StreamURL: d.StreamURL() + p.suffix,
			Width: p.Width, Height: p.Height, FPS: p.FPS, BitrateKbps: p.BitrateKbps,
			Snapshot: pipeline.Snapshot,
		}
	}
	submit := func(u rc.Update) {
		quality := u.Quality
		if quality == "" {
			quality = rc.DefaultQuality
		}
		// All consumers share the immutable input. Each encoder owns its own
		// output clock, keyframe state, cached slates and live preview.
		source := byQuality[quality]
		if source == nil {
			return
		}
		if u.SourceFPS > 0 || u.SourceWidth > 0 {
			old := source.observed.Load()
			if old == nil || old.FPS != u.SourceFPS || old.Width != u.SourceWidth || old.Height != u.SourceHeight {
				sample := &Video{Width: u.SourceWidth, Height: u.SourceHeight, FPS: u.SourceFPS}
				if sample.Width != 0 && (old == nil || old.Width == 0) {
					log.Printf("camera=%s sourceQuality=%s measuredResolution=%dx%d", d.camera, quality, sample.Width, sample.Height)
				}
				if sample.FPS != 0 && (old == nil || old.FPS == 0) {
					log.Printf("camera=%s sourceQuality=%s measuredFPS=%d autoFPS=%d", d.camera, quality, sample.FPS, min(media.MaxFPS, sample.FPS))
				}
				source.observed.Store(sample)
			}
		}
		for _, pipeline := range source.outputs {
			pipeline.Submit(u)
		}
	}
	submit(first)
	handler := onvif.New(onvif.Config{
		ID: cfg.Identity, Name: cfg.Name, UUID: d.uuid, MAC: d.mac, Host: cfg.AdvertisedHost,
		BaseURL: d.baseURL(), Username: cfg.Username, Password: secret, Profiles: profiles,
	})
	handler.SetMotion(first.Motion, first.At)
	server, err := rtsp.StartMulti(video, paths, cfg.Username, secret)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(parent)
	web := &http.Server{
		Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 75 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	var wg sync.WaitGroup
	start := func(run func() error) {
		wg.Go(func() { cancel(run()) })
	}
	// No blocking encode or network I/O in the recorder's input loop.
	start(func() error {
		for {
			u, err := port.Next(ctx)
			if err != nil {
				return err
			}
			if u.Camera != d.camera {
				return fmt.Errorf("unexpected camera on device port")
			}
			submit(u)
			handler.SetMotion(u.Motion, u.At)
		}
	})
	start(server.Wait)
	for i, pipeline := range pipelines {
		start(func() error {
			dynamic := func() bool { return server.DynamicFPS(paths[i]) }
			switch cfg.DynamicTiming {
			case TimingAlways:
				dynamic = func() bool { return true }
			case TimingNever:
				dynamic = nil
			}
			timing := media.Timing{Dynamic: dynamic}
			if profile := d.profiles[i]; profile.measureFPS || profile.measureSize {
				source := byQuality[profile.SourceQuality]
				timing.Calibration = func() (Video, bool) {
					return profile.calibrated(source.observed.Load())
				}
				timing.OnCalibration = func(v Video) error {
					log.Printf("camera=%s profile=%s restarting RTSP at %dx%d %d fps", d.camera, profile.token, v.Width, v.Height, v.FPS)
					handler.SetVideoFormat(profile.token, v.Width, v.Height, v.FPS)
					return server.RestartPath(paths[i])
				}
			}
			return pipeline.RunAdaptive(ctx, timing, func(au [][]byte, pts int64) error {
				return server.PublishPath(paths[i], au, pts)
			})
		})
	}
	select {
	case <-ctx.Done():
	case <-server.Ready():
		start(func() error { return web.Serve(ctl) })
		if cfg.DiscoveryInterface != "" {
			advertise := discovery.Device{UUID: d.uuid, Name: cfg.Name, DeviceURL: d.DeviceURL()}
			start(func() error { return advertise.Run(ctx, cfg.DiscoveryInterface) })
		}
		d.pipelines = pipelines
		close(d.ready)
	}
	<-ctx.Done()
	web.Close()
	server.Close()
	wg.Wait()
	// Signal contexts can carry a descriptive cause. Report normal parent
	// cancellation using the standard sentinel expected by the proxy.
	if parent.Err() != nil {
		return parent.Err()
	}
	return context.Cause(ctx)
}
