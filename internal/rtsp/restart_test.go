package rtsp_test

import (
	"bytes"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"

	"rosettacam/internal/rtsp"
)

func TestRestartPath(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s, err := rtsp.StartMulti(ln, []string{"/yard", "/yard/low"}, "reader", "pass")
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	defer s.Close()
	addr := ln.Addr().String()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RestartPath("/unknown"); err == nil {
		t.Fatal("accepted an unknown profile")
	}
	check(s.Publish(keyframe, 0))
	check(s.RestartPath("/yard"))
	check(s.RestartPath("/yard"))
	check(s.Publish(keyframe, 0))
	select {
	case <-s.Ready():
		t.Fatal("restarting one profile counted it twice towards readiness")
	default:
	}
	check(s.PublishPath("/yard/low", keyframe, 0))
	select {
	case <-s.Ready():
	default:
		t.Fatal("server did not become ready")
	}

	low := playPath(t, addr, "/yard/low", keyframe)
	check(s.PublishPath("/yard/low", keyframe, 18000))
	before := receive(t, low)
	const optIn = "/yard?videozfpsmode=dynamic&videozminfps=1"
	first, a := openReader(t, addr, optIn, keyframe)
	second, b := openReader(t, addr, optIn, keyframe)
	check(s.Publish(keyframe, 9000))
	receive(t, a)
	receive(t, b)
	if !s.DynamicFPS("/yard") {
		t.Fatal("expected dynamic readers")
	}

	check(s.RestartPath("/yard"))
	if s.DynamicFPS("/yard") {
		t.Fatal("old readers still counted")
	}
	for _, c := range []*gortsplib.Client{first, second} {
		done := make(chan struct{})
		go func() {
			c.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reader did not disconnect")
		}
	}
	check(s.Publish(predicted, 18000))
	c, u := client(t, "reader:pass@"+addr+"/yard")
	if _, res, err := c.Describe(u); err == nil || res == nil || res.StatusCode != base.StatusServiceUnavailable {
		t.Fatalf("DESCRIBE before a new IDR got %v, %v", res, err)
	}
	changed := [][]byte{bytes.Clone(keyframe[0]), keyframe[1], keyframe[2]}
	changed[0][3]++ // distinguish the new SPS from the old one
	check(s.Publish(changed, 0))
	reconnected := playPath(t, addr, "/yard", changed)
	check(s.Publish(changed, 6000))
	receive(t, reconnected)

	check(s.PublishPath("/yard/low", predicted, 36000))
	after := receive(t, low)
	if after.SSRC != before.SSRC || after.SequenceNumber != before.SequenceNumber+1 || after.Timestamp-before.Timestamp != 18000 {
		t.Fatal("restarting the main profile disturbed the other reader")
	}
	s.Close()
	if err := s.RestartPath("/yard"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("restart after shutdown: %v", err)
	}
}

func TestRestartDuringShutdown(t *testing.T) {
	s, addr := startServer(t)
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	play(t, addr)
	c, u := client(t, "reader:pass@"+addr+"/yard?videozfpsmode=dynamic&videozminfps=1")
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		// SETUP can complete, encounter an unavailable mount or get
		// disconnected. None of these outcomes may block shutdown.
		_, _ = c.Setup(desc.BaseURL, desc.Medias[0], 0, 0)
	})
	for _, action := range []func() error{
		func() error { return s.RestartPath("/yard") },
		func() error { return s.RestartPath("/yard") },
		func() error { return s.Publish(keyframe, 9000) },
		func() error { s.Close(); return nil },
	} {
		wg.Go(func() {
			if err := action(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("unexpected shutdown error: %v", err)
			}
		})
	}
	wg.Wait()
}
