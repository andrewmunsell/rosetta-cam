package virtualcam

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"sync"
	"time"

	rc "rosettacam"
	"rosettacam/internal/discovery"
	"rosettacam/internal/media"
	"rosettacam/internal/onvif"
	"rosettacam/internal/rtsp"
)

var _ rc.RecorderAdapter = (*Device)(nil)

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
	pipeline := media.NewPipeline(cfg.Video, cfg.Acceleration, cfg.Limiter)
	pipeline.Submit(first)
	handler := onvif.New(onvif.Config{
		ID: cfg.Identity, Name: cfg.Name, UUID: d.uuid, MAC: d.mac, Host: cfg.AdvertisedHost,
		BaseURL: d.baseURL(), StreamURL: d.StreamURL(), Username: cfg.Username, Password: secret,
		Width: cfg.Video.Width, Height: cfg.Video.Height, FPS: cfg.Video.FPS, BitrateKbps: cfg.Video.BitrateKbps,
		Snapshot: pipeline.Snapshot,
	})
	handler.SetMotion(first.Motion, first.At)
	server, err := rtsp.Start(video, "/"+d.camera, cfg.Username, secret)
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
			pipeline.Submit(u)
			handler.SetMotion(u.Motion, u.At)
		}
	})
	start(server.Wait)
	start(func() error { return pipeline.Run(ctx, server.Publish) })
	select {
	case <-ctx.Done():
	case <-server.Ready():
		start(func() error { return web.Serve(ctl) })
		if cfg.DiscoveryInterface != "" {
			advertise := discovery.Device{UUID: d.uuid, Name: cfg.Name, DeviceURL: d.DeviceURL()}
			start(func() error { return advertise.Run(ctx, cfg.DiscoveryInterface) })
		}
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
