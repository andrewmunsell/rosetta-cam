package worker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/worker/wire"
)

func TestStreamingChild(t *testing.T) {
	if os.Args[len(os.Args)-1] != "--streaming" {
		return
	}
	ctrl, media := os.NewFile(3, "control"), os.NewFile(4, "media")
	var init wire.Init
	if readMessage(ctrl, &init) != nil {
		os.Exit(1)
	}
	send := func(k wire.Kind) {
		if writeMessage(ctrl, &wire.Event{Version: 1, Kind: k, Device: "yard", MotionTriggered: k == wire.Kind_AVAILABLE}) != nil {
			os.Exit(2)
		}
	}
	send(wire.Kind_ONLINE)
	send(wire.Kind_AVAILABLE)
	var last uint64
	for _, op := range []wire.Media_Op{wire.Media_ATTACH, wire.Media_WAKE} {
		var cmd wire.Media
		if readMessage(media, &cmd) != nil || cmd.Op != op || cmd.Device != "yard" || cmd.Session <= last {
			os.Exit(3)
		}
		packet := &wire.Media{Version: 1, Device: cmd.Device, Session: cmd.Session, Op: wire.Media_H264, Size: 4, PtsNs: 20, DtsNs: 10}
		if last != 0 {
			packet.Session = last
			writeMessage(media, packet)
			media.Write([]byte("late"))
			packet.Session = cmd.Session
			packet.Op = wire.Media_HEVC
		}
		writeMessage(media, packet)
		send(wire.Kind_MOTION)
		media.Write([]byte("data"))
		var stop wire.Media
		if readMessage(media, &stop) != nil || stop.Op != wire.Media_STOP || stop.Session != cmd.Session {
			os.Exit(4)
		}
		last = cmd.Session
	}
	send(wire.Kind_UNAVAILABLE)
	ctrl.Read(make([]byte, 1))
}

func TestMediaSessionIsolation(t *testing.T) {
	a := NewStreaming(os.Args[0], []string{"-test.run=^TestStreamingChild$", "--", "--streaming"}, &wire.Init{Devices: []string{"yard", "gate"}}, map[string]rc.Capabilities{"yard": {RemoteWake: true}, "other": {RemoteWake: true}})
	if a.Camera("other").Capabilities().RemoteWake || !errors.Is(a.Camera("gate").Stream(t.Context(), rc.AllowWake, nil), rc.ErrUnsupported) {
		t.Fatal("unassigned capability")
	}
	c := a.Camera("yard")
	w := start(t, c)
	w.next(t, rc.Offline, true)
	w.next(t, rc.Offline, false)
	if !w.next(t, rc.Available, true).MotionTriggered {
		t.Fatal("lost motion attribution")
	}
	for i, mode := range []rc.OpenMode{rc.AttachOnly, rc.AllowWake} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var packet *rc.VideoPacket
		err := c.Stream(ctx, mode, func(f rc.Frame) { packet = f.Video; cancel() })
		cancel()
		if !errors.Is(err, context.Canceled) || packet == nil || packet.Codec != []rc.Codec{rc.CodecH264, rc.CodecH265}[i] || packet.PTS != 20 || packet.DTS != 10 || string(packet.Data) != "data" {
			t.Fatalf("session %v: %+v %v", i, packet, err)
		}
		w.next(t, rc.Motion, true)
	}
	w.next(t, rc.Available, false)
	w.cancel()
	<-w.done
}

func TestPrivateSnapshotScope(t *testing.T) {
	init := &wire.Init{Devices: []string{"yard", "live", "passive", "events"}}
	a := NewStreaming("", nil, init, map[string]rc.Capabilities{
		"yard": {SnapshotWake: true}, "live": {RemoteWake: true}, "passive": {},
	}, "yard")
	c := a.Camera("yard")
	a.devices["yard"].online = true
	for _, mode := range []rc.OpenMode{rc.AllowWake, rc.AttachOnly} {
		if err := c.Stream(t.Context(), mode, nil); !errors.Is(err, rc.ErrUnsupported) {
			t.Fatalf("snapshot-only camera accepted live mode %v: %v", mode, err)
		}
	}
	for _, kind := range []wire.Kind{wire.Kind_AVAILABLE, wire.Kind_UNAVAILABLE, wire.Kind_VIEW_START, wire.Kind_VIEW_END} {
		if err := a.dispatch(&wire.Event{Version: Version, Device: "yard", Kind: kind}); !errors.Is(err, rc.ErrInvalid) {
			t.Fatalf("snapshot-only camera accepted event %v: %v", kind, err)
		}
	}
	for _, alias := range []string{"live", "passive", "events"} {
		if err := a.Camera(alias).Stream(t.Context(), rc.SnapshotOnly, nil); !errors.Is(err, rc.ErrUnsupported) {
			t.Fatalf("unexpected snapshot permission on %s: %v", alias, err)
		}
	}
	if err := a.Camera("passive").Stream(t.Context(), rc.AttachOnly, nil); !errors.Is(err, rc.ErrUnavailable) {
		t.Fatalf("lost passive attachment: %v", err)
	}

	host, peer := net.Pipe()
	defer peer.Close()
	control, child := net.Pipe()
	defer child.Close()
	a.devices["yard"].sub = &subscription{}
	defer a.attachMedia(&mediaLink{Conn: host, streams: make(map[uint64]*pull)}, control)()
	peer.SetDeadline(time.Now().Add(5 * time.Second))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	var data []byte
	go func() {
		result <- c.Stream(ctx, rc.SnapshotOnly, func(f rc.Frame) {
			data = f.Video.Data
			cancel()
		})
	}()
	var cmd wire.Media
	if err := readMessage(peer, &cmd); err != nil || cmd.Op != wire.Media_WAKE || cmd.Device != "yard" {
		t.Fatalf("snapshot wake: %v %v", cmd.Op, err)
	}
	cmd.Op, cmd.Size = wire.Media_HEVC, 4
	if err := writeMessage(peer, &cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	var stop wire.Media
	if err := readMessage(peer, &stop); err != nil || stop.Op != wire.Media_STOP || stop.Session != cmd.Session {
		t.Fatalf("snapshot stop: %v %v", stop.Op, err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) || string(data) != "data" {
		t.Fatalf("snapshot frame: %q, %v", data, err)
	}
}

func TestMediaEnd(t *testing.T) {
	host, peer := net.Pipe()
	defer peer.Close()
	control, child := net.Pipe()
	defer child.Close()
	a := NewStreaming("", nil, &wire.Init{Devices: []string{"yard"}}, map[string]rc.Capabilities{"yard": {RemoteWake: true}})
	a.devices["yard"] = &device{online: true, sub: &subscription{}}
	defer a.attachMedia(&mediaLink{Conn: host, streams: make(map[uint64]*pull)}, control)()
	peer.SetDeadline(time.Now().Add(5 * time.Second))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, completed := range []bool{false, true} {
		result := make(chan error, 1)
		var data []byte
		go func() {
			result <- a.Camera("yard").Stream(ctx, rc.AllowWake, func(f rc.Frame) { data = append(data, f.Video.Data...) })
		}()
		var cmd wire.Media
		if err := readMessage(peer, &cmd); err != nil || cmd.Op != wire.Media_WAKE {
			t.Fatalf("wake: %v %v", cmd.Op, err)
		}
		if completed {
			cmd.Op, cmd.Size = wire.Media_H264, 4
			if err := writeMessage(peer, &cmd); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.Write([]byte("last")); err != nil {
				t.Fatal(err)
			}
		}
		cmd.Op, cmd.Size, cmd.Completed = wire.Media_END, 0, completed
		if err := writeMessage(peer, &cmd); err != nil {
			t.Fatal(err)
		}
		var stop wire.Media
		if err := readMessage(peer, &stop); err != nil || stop.Op != wire.Media_STOP || stop.Session != cmd.Session {
			t.Fatalf("stop: %v %v", stop.Op, err)
		}
		err := <-result
		if completed && (err != nil || string(data) != "last") || !completed && !errors.Is(err, rc.ErrUnavailable) {
			t.Fatalf("completed=%v: got %q, %v", completed, data, err)
		}
	}
}

func TestBadMediaHeader(t *testing.T) {
	for _, h := range []*wire.Media{
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_H264, Size: rc.MaxVideoPacketSize + 1},
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_WAKE},
		{Version: 1, Device: "gate", Session: 1, Op: wire.Media_END},
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_H264, Size: 1, Completed: true},
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_HEVC, Size: 1},
	} {
		var data bytes.Buffer
		l := &mediaLink{streams: map[uint64]*pull{1: {alias: "yard"}}}
		if err := writeMessage(&data, h); err != nil {
			t.Fatal(err)
		}
		if err := new(Account).receivePacket(l, &data); err == nil {
			t.Fatalf("accepted %+v", h)
		}
	}
}

type commandRecorder struct {
	net.Conn
	writes int
}

func (c *commandRecorder) Write(b []byte) (int, error) {
	c.writes++
	return len(b), nil
}

func TestCanceledQueuedWake(t *testing.T) {
	host, peer := net.Pipe()
	defer host.Close()
	defer peer.Close()
	conn := &commandRecorder{Conn: host}
	link := &mediaLink{Conn: conn, streams: make(map[uint64]*pull)}
	a := NewStreaming("", nil, &wire.Init{Devices: []string{"yard"}}, map[string]rc.Capabilities{"yard": {RemoteWake: true}})
	a.media = link
	a.devices["yard"] = &device{online: true, sub: &subscription{}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Keep the media writer busy until the request expires after admission.
	link.write.Lock()
	result := make(chan error, 1)
	go func() { result <- a.Camera("yard").Stream(ctx, rc.AllowWake, nil) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.mu.Lock()
		registered := len(link.streams) > 0
		a.mu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			link.write.Unlock()
			t.Fatal("pull was never registered")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	link.write.Unlock()
	if err := <-result; !errors.Is(err, context.Canceled) || conn.writes != 0 || len(link.streams) != 0 {
		t.Fatalf("canceled wake: err=%v writes=%d active=%d", err, conn.writes, len(link.streams))
	}
}
