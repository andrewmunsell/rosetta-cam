package worker

import (
	"bytes"
	"context"
	"errors"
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
		if writeMessage(ctrl, &wire.Event{Version: 1, Kind: k, Device: "yard"}) != nil {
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
	w.next(t, rc.Available, true)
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

func TestBadMediaHeader(t *testing.T) {
	for _, h := range []*wire.Media{
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_H264, Size: rc.MaxVideoPacketSize + 1},
		{Version: 1, Device: "yard", Session: 1, Op: wire.Media_WAKE},
		{Version: 1, Device: "gate", Session: 1, Op: wire.Media_END},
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
