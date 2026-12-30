// Package rtsp serves one camera's continuous H.264 feed over RTSP/TCP.
// Readers subscribe to the output without issuing camera wake requests.
package rtsp

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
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

// Server owns a single authenticated RTSP mount and its RTP timeline.
type Server struct {
	srv      *gortsplib.Server
	path     string
	username string
	password string
	ready    chan struct{}

	mu        sync.Mutex
	closed    bool
	stream    *gortsplib.ServerStream
	media     *description.Media
	encoder   *rtph264.Encoder
	lastPTS   int64
	lastNTP   time.Time
	timestamp uint32
}

// Start serves an absolute mount path such as /yard. On success the server
// owns the TCP listener. RTP and RTCP are interleaved on the RTSP connection.
func Start(listener net.Listener, path, username, password string) (*Server, error) {
	if !strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") || strings.ContainsAny(path, "?#") {
		return nil, errors.New("invalid RTSP mount path")
	}
	if username == "" || password == "" {
		return nil, errors.New("RTSP credentials required")
	}
	s := &Server{
		path:      path,
		username:  username,
		password:  password,
		ready:     make(chan struct{}),
		timestamp: rand.Uint32(),
	}
	s.srv = &gortsplib.Server{
		Handler:     s,
		RTSPAddress: listener.Addr().String(),
		Listen:      func(string, string) (net.Listener, error) { return listener, nil },
		// FFmpeg supports the legacy RTSP Digest challenge. Do not offer Basic.
		AuthMethods: []auth.Method{auth.MethodDigestMD5},
	}
	if err := s.srv.Start(); err != nil {
		return nil, err
	}
	return s, nil
}

// Ready closes when the first keyframe and its codec parameters are available.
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
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	stream := s.stream
	s.mu.Unlock()

	// Let in-flight RTSP handlers acquire the lock while shutting down.
	s.srv.Close()
	if stream != nil {
		stream.Close()
	}
}

// Publish accepts a complete access unit of immutable NAL units without
// start codes. PTS uses a 90 kHz clock. The encoder must repeat SPS/PPS on
// each IDR and keep the same profile for the life of the server.
func (s *Server) Publish(au [][]byte, pts int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}
	if len(au) == 0 {
		return errors.New("empty H.264 access unit")
	}
	if err := s.updateParameters(au); err != nil || s.stream == nil {
		return err
	}
	packets, err := s.encoder.Encode(au)
	if err != nil {
		return err
	}
	now := time.Now()
	first := s.lastNTP.IsZero()
	if !first {
		delta := pts - s.lastPTS
		if delta <= 0 {
			// An encoder restart resets PTS. Bridge only that gap using
			// elapsed time, then resume the encoder's exact frame cadence.
			delta = max(1, int64(now.Sub(s.lastNTP)*9/(100*time.Microsecond)))
		}
		s.timestamp += uint32(delta)
	}
	for _, packet := range packets {
		packet.Timestamp = s.timestamp
		if err := s.stream.WritePacketRTPWithNTP(s.media, packet, now); err != nil {
			return err
		}
	}
	s.lastPTS, s.lastNTP = pts, now
	if first {
		close(s.ready)
	}
	return nil
}

// A fallback encoder may signal different parameters for the same output
// profile. Existing readers receive them in-band. New readers also need the
// current sets in DESCRIBE, without replacing the stream or RTP clock.
func (s *Server) updateParameters(au [][]byte) error {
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
	if s.stream != nil {
		current := s.media.Formats[0].(*format.H264)
		if bytes.Equal(sps, current.SPS) && bytes.Equal(pps, current.PPS) {
			return nil
		}
	}
	var params h264.SPS
	if err := params.Unmarshal(sps); err != nil {
		return fmt.Errorf("invalid H.264 SPS: %w", err)
	}
	if s.stream != nil {
		current := s.media.Formats[0].(*format.H264)
		current.SPS, current.PPS = sps, pps
		s.stream.ReloadDesc()
		return nil
	}
	f := &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}
	encoder, err := f.CreateEncoder()
	if err != nil {
		return err
	}
	media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{f}}
	stream := &gortsplib.ServerStream{
		Server: s.srv,
		Desc:   &description.Session{Medias: []*description.Media{media}},
	}
	if err := stream.Initialize(); err != nil {
		return err
	}
	s.encoder, s.media, s.stream = encoder, media, stream
	return nil
}

func (s *Server) lookup(conn *gortsplib.ServerConn, req *base.Request, path string) (*base.Response, *gortsplib.ServerStream, error) {
	if !conn.VerifyCredentials(req, s.username, s.password) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	if path != s.path {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil || s.closed {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *Server) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return s.lookup(ctx.Conn, ctx.Request, ctx.Path)
}

func (s *Server) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return s.lookup(ctx.Conn, ctx.Request, ctx.Path)
}

func (s *Server) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// Disconnect a slow reader whose send queue filled without affecting others.
func (s *Server) OnStreamWriteError(ctx *gortsplib.ServerHandlerOnStreamWriteErrorCtx) {
	ctx.Session.Close()
}
