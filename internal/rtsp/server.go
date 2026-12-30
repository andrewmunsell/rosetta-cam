// Package rtsp serves one camera's continuous H.264 profiles over RTSP/TCP.
// Readers subscribe to the output without issuing camera wake requests.
package rtsp

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/auth"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

// Server owns one listener and an immutable set of authenticated RTSP mounts.
type Server struct {
	srv       *gortsplib.Server
	primary   string
	mounts    map[string]*mount
	username  string
	password  string
	ready     chan struct{}
	pending   atomic.Int64
	closeOnce sync.Once
}

// Each profile has its own codec parameters, RTP sequence and clock.
// Publishing a large keyframe does not hold a lock on any other profile.
type mount struct {
	path      string
	mu        sync.Mutex
	closed    bool
	stream    *gortsplib.ServerStream
	media     *description.Media
	encoder   *rtph264.Encoder
	readers   map[*gortsplib.ServerSession]bool
	lastPTS   int64
	lastNTP   time.Time
	timestamp uint32
}

// Start serves an absolute mount path such as /yard. On success the server
// owns the TCP listener. RTP and RTCP are interleaved on the RTSP connection.
func Start(listener net.Listener, path, username, password string) (*Server, error) {
	return StartMulti(listener, []string{path}, username, password)
}

// StartMulti serves independent profiles on a single authenticated listener.
// The first path is the default for Publish. PublishPath selects any mount.
func StartMulti(listener net.Listener, paths []string, username, password string) (*Server, error) {
	if len(paths) == 0 {
		return nil, errors.New("at least one RTSP mount required")
	}
	if username == "" || password == "" {
		return nil, errors.New("RTSP credentials required")
	}
	s := &Server{
		primary:  paths[0],
		mounts:   make(map[string]*mount, len(paths)),
		username: username,
		password: password,
		ready:    make(chan struct{}),
	}
	for _, name := range paths {
		if !path.IsAbs(name) || name == "/" || path.Clean(name) != name || strings.ContainsAny(name, "?#") {
			return nil, errors.New("invalid RTSP mount path")
		}
		if _, ok := s.mounts[name]; ok {
			return nil, fmt.Errorf("duplicate RTSP mount %q", name)
		}
		s.mounts[name] = &mount{
			path: name, timestamp: rand.Uint32(),
			readers: make(map[*gortsplib.ServerSession]bool),
		}
	}
	s.pending.Store(int64(len(paths)))
	s.srv = &gortsplib.Server{
		Handler:     s,
		RTSPAddress: listener.Addr().String(),
		Listen:      func(string, string) (net.Listener, error) { return listener, nil },
		// Publish queues a whole picture in one burst. An 8 MiB IDR needs
		// about 5,800 fragments at 1,448 bytes each. gortsplib requires a
		// power of two and still disconnects readers that fall behind.
		WriteQueueSize: 8192,
		// FFmpeg supports the legacy RTSP Digest challenge. Do not offer Basic.
		AuthMethods: []auth.Method{auth.MethodDigestMD5},
	}
	if err := s.srv.Start(); err != nil {
		return nil, err
	}
	return s, nil
}

// Ready closes once every mount has a complete keyframe and codec parameters.
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Wait returns the listener error, or nil for a normal Close.
func (s *Server) Wait() error {
	err := s.srv.Wait()
	if errors.Is(err, liberrors.ErrServerTerminated{}) {
		return nil
	}
	return err
}

// Close disconnects all readers and stops the listener.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		for _, m := range s.mounts {
			m.mu.Lock()
			m.closed = true
			m.mu.Unlock()
		}
		// Let in-flight RTSP handlers acquire their mount locks during shutdown.
		s.srv.Close()
		for _, m := range s.mounts {
			if m.stream != nil {
				m.stream.Close()
			}
		}
	})
}

// RestartPath disconnects just this profile's readers and requires fresh
// SPS/PPS and an IDR before the next DESCRIBE or SETUP. Keep the RTP clock
// and first-publication marker so the server's readiness never resets.
func (s *Server) RestartPath(path string) error {
	m := s.mounts[path]
	if m == nil {
		return fmt.Errorf("unknown RTSP mount %q", path)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return net.ErrClosed
	}
	old := m.stream
	m.stream, m.media, m.encoder = nil, nil, nil
	clear(m.readers)
	m.mu.Unlock()

	// Session callbacks also take the mount lock.
	if old != nil {
		old.Close()
	}
	return nil
}

// Publish accepts a complete access unit of immutable NAL units without
// start codes. PTS uses a 90 kHz clock. The encoder must repeat SPS/PPS on
// each IDR and keep the same profile for the life of the server.
func (s *Server) Publish(au [][]byte, pts int64) error {
	return s.PublishPath(s.primary, au, pts)
}

// PublishPath publishes one access unit on the specified profile only.
func (s *Server) PublishPath(path string, au [][]byte, pts int64) error {
	m := s.mounts[path]
	if m == nil {
		return fmt.Errorf("unknown RTSP mount %q", path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return net.ErrClosed
	}
	if len(au) == 0 {
		return errors.New("empty H.264 access unit")
	}
	initializing := m.stream == nil
	if err := m.updateParameters(s.srv, au); err != nil || m.stream == nil {
		return err
	}
	now := time.Now()
	first := m.lastNTP.IsZero()
	if !first {
		delta := pts - m.lastPTS
		if delta <= 0 {
			// An encoder restart resets PTS. Bridge only that gap using
			// elapsed time, then resume the encoder's exact frame cadence.
			delta = max(1, int64(now.Sub(m.lastNTP)*9/(100*time.Microsecond)))
		}
		m.timestamp += uint32(delta)
	}
	// Seed RTP-Info on each new stream. Between readers only the clock
	// and current SDP are needed. SETUP registers a reader before PLAY.
	if !initializing && len(m.readers) == 0 {
		m.lastPTS, m.lastNTP = pts, now
		return nil
	}
	packets, err := m.encoder.Encode(au)
	if err != nil {
		return err
	}
	for _, packet := range packets {
		packet.Timestamp = m.timestamp
		if err := m.stream.WritePacketRTPWithNTP(m.media, packet, now); err != nil {
			return err
		}
	}
	m.lastPTS, m.lastNTP = pts, now
	if first && s.pending.Add(-1) == 0 {
		close(s.ready)
	}
	return nil
}

// A fallback encoder may signal different parameters for the same output
// profile. Existing readers receive them in-band. New readers also need the
// current sets in DESCRIBE, without replacing the stream or RTP clock.
func (m *mount) updateParameters(srv *gortsplib.Server, au [][]byte) error {
	var sps, pps []byte
	var idr bool
	for _, nal := range au {
		if len(nal) == 0 {
			return errors.New("empty H.264 NAL unit")
		}
		switch h264.NALUType(nal[0] & 31) {
		case h264.NALUTypeSPS:
			sps = nal
		case h264.NALUTypePPS:
			pps = nal
		case h264.NALUTypeIDR:
			idr = len(nal) > 1
		}
	}
	if !idr || sps == nil || len(pps) < 2 {
		return nil
	}
	if m.stream != nil {
		current := m.media.Formats[0].(*format.H264)
		if bytes.Equal(sps, current.SPS) && bytes.Equal(pps, current.PPS) {
			return nil
		}
	}
	var params h264.SPS
	if err := params.Unmarshal(sps); err != nil {
		return fmt.Errorf("invalid H.264 SPS: %w", err)
	}
	if m.stream != nil {
		current := m.media.Formats[0].(*format.H264)
		current.SPS, current.PPS = sps, pps
		m.stream.ReloadDesc()
		return nil
	}
	f := &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}
	encoder, err := f.CreateEncoder()
	if err != nil {
		return err
	}
	media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{f}}
	stream := &gortsplib.ServerStream{
		Server: srv,
		Desc:   &description.Session{Medias: []*description.Media{media}},
	}
	if err := stream.Initialize(); err != nil {
		return err
	}
	m.encoder, m.media, m.stream = encoder, media, stream
	return nil
}

func (s *Server) lookup(conn *gortsplib.ServerConn, req *base.Request, path string) (*base.Response, *gortsplib.ServerStream, error) {
	if !conn.VerifyCredentials(req, s.username, s.password) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	m := s.mounts[path]
	if m == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stream == nil || m.closed {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, m.stream, nil
}

func (s *Server) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return s.lookup(ctx.Conn, ctx.Request, ctx.Path)
}

func (s *Server) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	resp, stream, err := s.lookup(ctx.Conn, ctx.Request, ctx.Path)
	if stream != nil {
		// A second track request racing a restart cannot switch the
		// existing gortsplib session to a different stream.
		if bound := ctx.Session.Stream(); bound != nil && bound != stream {
			return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
		}
		// gortsplib checks the requested track after OnSetup. Stage only the
		// stream and capability until the SETUP actually succeeds.
		ctx.Conn.SetUserData(setupRequest{stream: stream, dynamic: requestsDynamicFPS(ctx.Query)})
	}
	return resp, stream, err
}

// Accept an explicit Axis-style request for dynamic video down to one
// frame per second. Ignore unrelated options, but fail closed on duplicate
// parameters, malformed queries or any other Zipstream settings.
func requestsDynamicFPS(query string) bool {
	if query == "" || strings.HasPrefix(query, "&") || strings.HasSuffix(query, "&") || strings.Contains(query, "&&") {
		return false
	}
	q, err := url.ParseQuery(query)
	if err != nil || q.Get("videozfpsmode") != "dynamic" {
		return false
	}
	if minFPS := q.Get("videozminfps"); minFPS != "0" && minFPS != "1" {
		return false
	}
	for key, values := range q {
		if key == "" || strings.TrimSpace(key) != key || len(values) != 1 {
			return false
		}
		if strings.HasPrefix(strings.ToLower(key), "videoz") && key != "videozfpsmode" && key != "videozminfps" {
			return false
		}
	}
	return true
}

type setupRequest struct {
	stream  *gortsplib.ServerStream
	dynamic bool
}

// OnResponse runs before the reply is sent. Requests are serialized on
// each connection, and a successful SETUP has now bound its session.
func (s *Server) OnResponse(conn *gortsplib.ServerConn, res *base.Response) {
	req, ok := conn.UserData().(setupRequest)
	if !ok {
		return
	}
	conn.SetUserData(nil)
	session := conn.Session()
	if res.StatusCode != base.StatusOK || session == nil {
		return
	}
	m := s.mounts[session.Path()]
	m.mu.Lock()
	if m.closed || req.stream != m.stream {
		// Ignore late responses from the previous stream.
		m.mu.Unlock()
		return
	}
	m.readers[session] = req.dynamic
	m.mu.Unlock()
	if os.Getenv("ROSETTA_CAM_TRACE_PROFILES") == "1" {
		// Never log the URL, which may include credentials or other tokens.
		log.Printf("profile trace RTSP SETUP mount=%q dynamicFPS=%t", m.path, req.dynamic)
	}
}

func (s *Server) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	if m := s.mounts[ctx.Session.Path()]; m != nil {
		m.mu.Lock()
		delete(m.readers, ctx.Session)
		m.mu.Unlock()
	}
}

// DynamicFPS reports whether every established reader explicitly requested
// dynamic FPS on this shared output. Empty mounts use the default cadence.
func (s *Server) DynamicFPS(path string) bool {
	m := s.mounts[path]
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, dynamic := range m.readers {
		if !dynamic {
			return false
		}
	}
	return !m.closed && len(m.readers) > 0
}

func (s *Server) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// Disconnect a slow reader whose send queue filled without affecting others.
func (s *Server) OnStreamWriteError(ctx *gortsplib.ServerHandlerOnStreamWriteErrorCtx) {
	ctx.Session.Close()
}
