package virtualcam

import (
	"context"
	"errors"
	"fmt"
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

// Run binds both ports before serving either. Credentials are read only at
// startup and are never placed in endpoint URLs or encoder arguments.
func (d *Device) Run(ctx context.Context, port rc.RecorderPort) error {
	secret, err := password(d.cfg.PasswordFile)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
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
	var frame atomic.Pointer[rc.Frame]
	frame.Store(&first.Frame)
	latest := func() []byte { return frame.Load().JPEG }
	cfg := d.cfg
	handler := onvif.New(onvif.Config{
		ID: cfg.Identity, Name: cfg.Name, UUID: d.uuid, MAC: d.mac, Host: cfg.AdvertisedHost,
		BaseURL: d.baseURL(), StreamURL: d.StreamURL(), Username: cfg.Username, Password: secret,
		Width: cfg.Video.Width, Height: cfg.Video.Height, FPS: cfg.Video.FPS, BitrateKbps: cfg.Video.BitrateKbps,
		Snapshot: latest,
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
			frame.Store(&u.Frame)
			handler.SetMotion(u.Motion, u.At)
		}
	})
	start(server.Wait)
	start(func() error { return encode(ctx, cfg.Video, latest, server.Publish) })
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

// Restart a failed child without replacing the stream or its subscribers.
// Stop on a persistent failure rather than advertising a frozen feed.
func encode(ctx context.Context, cfg Video, latest func() []byte, publish func([][]byte, int64) error) error {
	retries := 0
	for {
		started := time.Now()
		err := media.Run(ctx, cfg, latest, publish)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) > time.Minute {
			retries = 0
		}
		if retries >= 2 || errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("H.264 encoder: %w", err)
		}
		retries++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(retries) * time.Second):
		}
	}
}
