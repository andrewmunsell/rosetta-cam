package rtsp_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/rtp"

	"rosettacam/internal/rtsp"
)

// Two 16x16 solid green frames encoded with libx264 baseline. The wire tests
// don't need an installed encoder, camera or NVR.
var keyframe = [][]byte{
	{0x67, 0x42, 0xc0, 0x0a, 0xd9, 0x1e, 0xc0, 0x44, 0, 0, 3, 0, 4, 0, 0, 3, 0, 0x50, 0x3c, 0x48, 0x99, 0x20},
	{0x68, 0xcb, 0x83, 0xcb, 0x20},
	{0x65, 0x88, 0x84, 0x0e, 0xf1, 0x18, 0xa0, 0, 0x26, 0x77, 0x1c, 0, 4, 0x62, 0x63, 0x80, 0, 0x8f, 0xee},
}
var predicted = [][]byte{{0x41, 0x9a, 0x38, 0x1b, 0xea}}

func startServer(t *testing.T) (*rtsp.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, ln)
}

func serve(t *testing.T, ln net.Listener) (*rtsp.Server, string) {
	t.Helper()
	s, err := rtsp.Start(ln, "/yard", "reader", "pass")
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, ln.Addr().String()
}

// Stall just the first reader's interleaved media writes after a real RTSP
// handshake. This avoids depending on OS socket buffers or network timing.
type stallFirstListener struct {
	net.Listener
	first *stalledConn
}

func (l *stallFirstListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil || l.first == nil {
		return c, err
	}
	first := l.first
	l.first = nil
	first.Conn = c
	return first, nil
}

type stalledConn struct {
	net.Conn
	blocked chan struct{}
	closed  context.Context
	release context.CancelFunc
}

func (c *stalledConn) Write(b []byte) (int, error) {
	if len(b) > 0 && b[0] == '$' {
		close(c.blocked)
		<-c.closed.Done()
		return 0, net.ErrClosed
	}
	return c.Conn.Write(b)
}

func (c *stalledConn) Close() error {
	c.release()
	return c.Conn.Close()
}

func TestStalledReaderIsIsolated(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// A deadline also unblocks the fake Write if Publish ever blocks on it.
	closed, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	slow := &stalledConn{blocked: make(chan struct{}), closed: closed, release: release}
	s, addr := serve(t, &stallFirstListener{Listener: ln, first: slow})
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	play(t, addr)
	fast := play(t, addr)
	if err := s.Publish(keyframe, 9000); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.blocked:
	case <-closed.Done():
		t.Fatal("first reader never blocked on RTP")
	}
	first := receive(t, fast)

	// A synthetic 6 MiB IDR bursts into over 4,000 RTP fragments.
	// Two pictures must overflow only the blocked reader's queue.
	idr := bytes.Repeat([]byte{0x88}, 6<<20)
	copy(idr, keyframe[2])
	large := [][]byte{keyframe[0], keyframe[1], idr}
	decoder, err := (&format.H264{PacketizationMode: 1}).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	prev := first
	for i, want := range [][][]byte{large, large, predicted} {
		if err := s.Publish(want, int64(i+2)*9000); err != nil {
			t.Fatal(err)
		}
		for {
			p := receive(t, fast)
			if p.SSRC != first.SSRC || p.SequenceNumber != prev.SequenceNumber+1 {
				t.Fatalf("healthy reader lost continuity during picture %d", i)
			}
			prev = p
			got, ts, err := decoder.Decode2(p)
			if errors.Is(err, rtph264.ErrMorePacketsNeeded) {
				continue
			}
			if err != nil || ts != first.Timestamp+uint32(i+1)*9000 || !reflect.DeepEqual(got, want) {
				t.Fatalf("healthy reader received an invalid picture %d: %v", i, err)
			}
			break
		}
	}
	select {
	case <-closed.Done():
		if closed.Err() != context.Canceled {
			t.Fatal("stalled write hit the test deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("server failed to disconnect the stalled reader")
	}
}

func client(t *testing.T, target string) (*gortsplib.Client, *base.URL) {
	t.Helper()
	u, err := base.ParseURL("rtsp://" + target)
	if err != nil {
		t.Fatal(err)
	}
	proto := gortsplib.ProtocolTCP
	c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto, ReadTimeout: 3 * time.Second}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, u
}

func TestDescribe(t *testing.T) {
	s, addr := startServer(t)
	path := "reader:pass@" + addr + "/yard"
	for _, invalid := range [][][]byte{nil, {nil}, {{0x67}, keyframe[1], keyframe[2]}} {
		if err := s.Publish(invalid, 0); err == nil {
			t.Fatalf("accepted invalid H.264 input %x", invalid)
		}
	}
	for _, incomplete := range [][][]byte{predicted, keyframe[:2], keyframe[2:]} {
		if err := s.Publish(incomplete, 0); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-s.Ready():
		t.Fatal("advertised stream before a complete keyframe")
	default:
	}
	c, u := client(t, path)
	if _, res, err := c.Describe(u); err == nil || res == nil || res.StatusCode != base.StatusServiceUnavailable {
		t.Fatalf("before ready got %v, %v", res, err)
	}
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Ready():
	default:
		t.Fatal("not ready after keyframe")
	}
	for _, test := range []struct {
		target string
		want   base.StatusCode
	}{
		{addr + "/yard", base.StatusUnauthorized},
		{"reader:wrong@" + addr + "/yard", base.StatusUnauthorized},
		{"reader:pass@" + addr + "/other", base.StatusNotFound},
	} {
		c, u := client(t, test.target)
		_, res, err := c.Describe(u)
		if err == nil || res == nil || res.StatusCode != test.want {
			t.Fatalf("want %d, got %v, %v", test.want, res, err)
		}
		if u.User == nil {
			h := res.Header["WWW-Authenticate"]
			if len(h) != 1 || !strings.HasPrefix(h[0], "Digest ") {
				t.Fatalf("expected only Digest challenge, got %v", h)
			}
		}
	}

	// A reader can skip DESCRIBE and try to SETUP the track directly.
	c, u = client(t, path)
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	c, u = client(t, addr+"/yard/")
	_, err = c.Setup(u, desc.Medias[0], 0, 0)
	if status, ok := errors.AsType[liberrors.ErrClientBadStatusCode](err); !ok || status.Code != base.StatusUnauthorized {
		t.Fatalf("unauthenticated SETUP got %v", err)
	}
}

func play(t *testing.T, addr string) <-chan *rtp.Packet {
	t.Helper()
	return playPath(t, addr, "/yard", keyframe)
}

func playPath(t *testing.T, addr, path string, params [][]byte) <-chan *rtp.Packet {
	t.Helper()
	_, packets := openReader(t, addr, path, params)
	return packets
}

func openReader(t *testing.T, addr, path string, params [][]byte) (*gortsplib.Client, <-chan *rtp.Packet) {
	t.Helper()
	c, u := client(t, "reader:pass@"+addr+path)
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	var f *format.H264
	media := desc.FindFormat(&f)
	if media == nil || !bytes.Equal(f.SPS, params[0]) || !bytes.Equal(f.PPS, params[1]) {
		t.Fatal("missing H.264 codec parameters in SDP")
	}
	if _, err := c.Setup(desc.BaseURL, media, 0, 0); err != nil {
		t.Fatal(err)
	}
	packets := make(chan *rtp.Packet, 8)
	c.OnPacketRTP(media, f, func(p *rtp.Packet) {
		select {
		case packets <- p.Clone():
		case <-t.Context().Done(): // release the reader if a test fails mid-picture
		}
	})
	if _, err := c.Play(nil); err != nil {
		t.Fatal(err)
	}
	return c, packets
}

func TestProfileTrace(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	defer log.SetFlags(log.Flags())
	log.SetOutput(&out)
	log.SetFlags(0)
	s, addr := startServer(t)
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROSETTA_CAM_TRACE_PROFILES", "")
	play(t, addr)
	t.Setenv("ROSETTA_CAM_TRACE_PROFILES", "1")
	c, u := client(t, "reader:pass@"+addr+"/yard")
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	anonymous, path := client(t, addr+"/yard/")
	if _, err := anonymous.Setup(path, desc.Medias[0], 0, 0); err == nil {
		t.Fatal("anonymous setup succeeded")
	}
	// gortsplib rejects an unknown track after authenticating the reader.
	// It must neither affect the profile cadence nor produce a success trace.
	bad, u := client(t, "reader:pass@"+addr+"/yard?videozfpsmode=dynamic&videozminfps=1")
	desc, _, err = bad.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	desc.Medias[0].Control = "trackID=42"
	if _, err := bad.Setup(desc.BaseURL, desc.Medias[0], 0, 0); err == nil || s.DynamicFPS("/yard") {
		t.Fatal("invalid track enabled dynamic FPS")
	}
	play(t, addr)
	playPath(t, addr, "/yard?token=secret&videozfpsmode=dynamic&videozminfps=1", keyframe)
	if got := out.String(); got != "profile trace RTSP SETUP mount=\"/yard\" dynamicFPS=false\n"+
		"profile trace RTSP SETUP mount=\"/yard\" dynamicFPS=true\n" {
		t.Fatalf("unexpected trace %q", got)
	}
}

func TestDynamicFPS(t *testing.T) {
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
	for _, path := range []string{"/yard", "/yard/low"} {
		if err := s.PublishPath(path, keyframe, 0); err != nil {
			t.Fatal(err)
		}
	}
	addr := "reader:pass@" + ln.Addr().String()
	const dynamic = "?videozfpsmode=dynamic&videozminfps=1"
	c, u := client(t, addr+"/yard"+dynamic)
	desc, _, err := c.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	if s.DynamicFPS("/yard") || s.DynamicFPS("/missing") {
		t.Fatal("DESCRIBE alone should not enable dynamic FPS")
	}
	if _, err := c.Setup(desc.BaseURL, desc.Medias[0], 0, 0); err != nil {
		t.Fatal(err)
	}
	if !s.DynamicFPS("/yard") || s.DynamicFPS("/yard/low") {
		t.Fatal("SETUP did not enable dynamic FPS only on its own profile")
	}
	if _, err := c.Play(nil); err != nil {
		t.Fatal(err)
	}
	playPath(t, ln.Addr().String(), "/yard/low", keyframe)
	second, u := client(t, addr+"/yard?videozminfps=0&videozfpsmode=dynamic")
	desc, _, err = second.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Setup(desc.BaseURL, desc.Medias[0], 0, 0); err != nil {
		t.Fatal(err)
	}
	if !s.DynamicFPS("/yard") || s.DynamicFPS("/yard/low") {
		t.Fatal("independent profile or second dynamic reader disabled dynamic FPS")
	}
	// A client may describe a dynamic stream, then omit the request in
	// SETUP. Honor the actual track request before the reader begins PLAY.
	fixed, u := client(t, addr+"/yard"+dynamic)
	desc, _, err = fixed.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	desc.BaseURL.RawQuery = ""
	desc.BaseURL.Path = "/yard/"
	if _, err := fixed.Setup(desc.BaseURL, desc.Medias[0], 0, 0); err != nil {
		t.Fatal(err)
	}
	if s.DynamicFPS("/yard") {
		t.Fatal("fixed reader did not restore default cadence")
	}
	// A server observes client teardown asynchronously.
	waitFor := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for s.DynamicFPS("/yard") != want {
			if time.Now().After(deadline) {
				t.Fatalf("dynamic FPS did not return to %v after teardown", want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	fixed.Close()
	waitFor(true)
	second.Close()
	c.Close()
	waitFor(false)
}

func TestMultipleMounts(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	for _, paths := range [][]string{nil, {"yard"}, {"/yard", "/yard"}, {"/yard", "/yard/"}, {"/yard/../other"}, {"/yard?x"}} {
		if bad, err := rtsp.StartMulti(ln, paths, "reader", "pass"); err == nil {
			bad.Close()
			t.Fatalf("accepted invalid mounts %v", paths)
		}
	}
	s, err := rtsp.StartMulti(ln, []string{"/yard", "/yard/low"}, "reader", "pass")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PublishPath("/yard/unknown", keyframe, 0); err == nil {
		t.Fatal("published on an unconfigured mount")
	}
	for _, pts := range []int64{0, 9000} {
		if err := s.Publish(keyframe, pts); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PublishPath("/yard/low", predicted, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Ready():
		t.Fatal("server became ready without a keyframe for each profile")
	default:
	}
	for _, tc := range []struct {
		target string
		want   base.StatusCode
	}{
		{addr + "/yard/low", base.StatusUnauthorized},
		{"reader:pass@" + addr + "/yard/low", base.StatusServiceUnavailable},
		{"reader:pass@" + addr + "/yard/unknown", base.StatusNotFound},
	} {
		c, u := client(t, tc.target)
		if _, res, err := c.Describe(u); err == nil || res == nil || res.StatusCode != tc.want {
			t.Fatalf("want %d, got %v, %v", tc.want, res, err)
		}
	}
	second := [][]byte{bytes.Clone(keyframe[0]), keyframe[1], keyframe[2]}
	second[0][3]++ // distinguish the profiles' SPS levels in SDP and RTP
	if err := s.PublishPath("/yard/low", second, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Ready():
	default:
		t.Fatal("server did not become ready after both initial keyframes")
	}

	profiles := []struct {
		path   string
		au     [][]byte
		step   int64
		reader <-chan *rtp.Packet
	}{
		{"/yard", keyframe, 9000, play(t, addr)},
		{"/yard/low", second, 18000, playPath(t, addr, "/yard/low", second)},
	}
	var wg sync.WaitGroup
	for _, profile := range profiles {
		wg.Go(func() {
			for i := int64(2); i < 6; i++ {
				if err := s.PublishPath(profile.path, profile.au, i*profile.step); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	for _, profile := range profiles {
		decoder, err := (&format.H264{PacketizationMode: 1}).CreateDecoder()
		if err != nil {
			t.Fatal(err)
		}
		var prev *rtp.Packet
		for range 4 {
			p := receive(t, profile.reader)
			au, _, err := decoder.Decode2(p)
			if err != nil || !reflect.DeepEqual(au, profile.au) {
				t.Fatalf("%s: unexpected access unit %x, %v", profile.path, au, err)
			}
			if prev != nil && (p.SequenceNumber != prev.SequenceNumber+1 ||
				p.Timestamp-prev.Timestamp != uint32(profile.step) || p.SSRC != prev.SSRC) {
				t.Fatalf("%s: RTP timeline discontinuity", profile.path)
			}
			prev = p
		}
	}
	s.Close()
	if err := s.PublishPath("/yard/low", predicted, 0); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("secondary publish after close: %v", err)
	}
}

func TestIdleMountSkipsPacketsAndKeepsCurrentSDP(t *testing.T) {
	s, addr := startServer(t)
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	changed := [][]byte{bytes.Clone(keyframe[0]), keyframe[1], keyframe[2]}
	changed[0][3]++
	if err := s.Publish(changed, 9000); err != nil {
		t.Fatal(err)
	}
	pts := int64(9000)
	allocs := testing.AllocsPerRun(100, func() {
		pts += 9000
		if err := s.Publish(changed, pts); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("unread stream allocated %.1f objects per access unit", allocs)
	}
	late := playPath(t, addr, "/yard", changed)
	if err := s.Publish(changed, pts+9000); err != nil {
		t.Fatal(err)
	}
	first := receive(t, late)
	if err := s.Publish(predicted, pts+18000); err != nil {
		t.Fatal(err)
	}
	second := receive(t, late)
	if second.SequenceNumber != first.SequenceNumber+1 || second.Timestamp-first.Timestamp != 9000 {
		t.Fatal("reader following idle interval lost RTP continuity")
	}
}

func TestTwoReadersAndEncoderRestart(t *testing.T) {
	s, addr := startServer(t)
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	a, b := play(t, addr), play(t, addr)
	decoder, err := (&format.H264{PacketizationMode: 1}).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var previous *rtp.Packet
	for _, frame := range []struct {
		au  [][]byte
		pts int64
	}{
		{keyframe, 9000}, {predicted, 18000},
		{keyframe, 0}, {predicted, 9000},
	} {
		if err := s.Publish(frame.au, frame.pts); err != nil {
			t.Fatal(err)
		}
		p := receive(t, a)
		if !reflect.DeepEqual(p, receive(t, b)) {
			t.Fatal("readers received different packets")
		}
		got, _, err := decoder.Decode2(p)
		if err != nil || !reflect.DeepEqual(got, frame.au) {
			t.Fatalf("depacketized %x, %v", got, err)
		}
		if previous != nil {
			if p.SSRC != previous.SSRC || p.SequenceNumber != previous.SequenceNumber+1 {
				t.Fatal("RTP stream identity or sequence number changed")
			}
			delta := p.Timestamp - previous.Timestamp
			if delta == 0 || delta > 90000 || (frame.pts != 0 && delta != 9000) {
				t.Fatalf("unexpected RTP timestamp delta %d", delta)
			}
		}
		previous = p
	}
	s.Close()
	if err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(predicted, 18000); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Publish after Close: %v", err)
	}
}

func receive(t *testing.T, ch <-chan *rtp.Packet) *rtp.Packet {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RTP")
		return nil
	}
}

func TestDescribeTracksEncoderChanges(t *testing.T) {
	s, addr := startServer(t)
	if err := s.Publish(keyframe, 0); err != nil {
		t.Fatal(err)
	}
	reader := play(t, addr)
	changed := [][]byte{bytes.Clone(keyframe[0]), keyframe[1], keyframe[2]}
	changed[0][3]++ // same geometry, different level
	for i, frame := range [][][]byte{changed, keyframe} {
		if err := s.Publish(frame, int64(i+1)*9000); err != nil {
			t.Fatal(err)
		}
		c, u := client(t, "reader:pass@"+addr+"/yard")
		desc, _, err := c.Describe(u)
		if err != nil {
			t.Fatal(err)
		}
		var f *format.H264
		if desc.FindFormat(&f) == nil || !bytes.Equal(f.SPS, frame[0]) {
			t.Fatal("stale parameters after encoder change")
		}
		select {
		case <-reader:
		case <-time.After(2 * time.Second):
			t.Fatal("lost existing reader")
		}
	}
}
