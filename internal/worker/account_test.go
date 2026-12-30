package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	rc "rosettacam"
	"rosettacam/internal/worker/wire"
)

// Re-exec this test as a real worker on the inherited control socket.
func TestWorkerProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--worker" {
		return
	}
	socket := os.NewFile(3, "child")
	var init wire.Init
	if readMessage(socket, &init) != nil || init.Version != Version || init.Account != "home" ||
		!slices.Equal(init.Devices, []string{"yard", "gate"}) || os.Getenv("TEST_SECRET") != "" {
		os.Exit(2)
	}
	path := init.Settings["trace"]
	trace := func(text string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		if _, err := f.WriteString(text); err != nil || f.Close() != nil {
			os.Exit(2)
		}
	}
	send := func(alias string, kind wire.Kind, id string) {
		if writeMessage(socket, &wire.Event{Version: Version, Kind: kind, Device: alias, Id: id}) != nil {
			os.Exit(2)
		}
	}

	_, err := os.Stat(path)
	first := errors.Is(err, os.ErrNotExist)
	trace("start ")
	action := os.Args[len(os.Args)-1]
	if action == "retry" {
		os.Stdout.WriteString("timing\n")
		os.Stderr.WriteString("private\n")
	}
	if action == "denied" {
		send("", wire.Kind_DENIED, "")
	} else {
		send("", wire.Kind_HEARTBEAT, "")
		send("yard", wire.Kind_ONLINE, "")
		if first {
			switch action {
			case "crash":
				os.Exit(3)
			case "stall":
				// Begin a frame but let its deadline elapse.
				socket.Write([]byte{0, 0, 0, 1})
			case "retry":
				send("", wire.Kind_RETRY, "")
			case "unassigned":
				send("unknown", wire.Kind_MOTION, "")
			}
		}
		if !first || action == "ok" {
			send("gate", wire.Kind_ONLINE, "")
			send("gate", wire.Kind_MOTION, "startup")
			send("yard", wire.Kind_MOTION, "pulse")
		}
	}
	io.Copy(io.Discard, socket)
	trace("stop ")
}

func fake(t *testing.T, action string) (*Account, func() string) {
	t.Helper()
	t.Setenv("TEST_SECRET", "do not forward")
	path := filepath.Join(t.TempDir(), "trace")
	args := []string{"-test.run=^TestWorkerProcess$", "--", "--worker", action}
	a := New(os.Args[0], args, &wire.Init{
		Account: "home", Devices: []string{"yard", "gate"}, Settings: map[string]string{"trace": path},
	})
	a.backoff = 10 * time.Millisecond
	return a, func() string {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(b)
	}
}

type watcher struct {
	cancel context.CancelFunc
	events chan rc.Event
	done   chan error
}

func start(t *testing.T, c rc.CameraAdapter) *watcher {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	w := &watcher{cancel, make(chan rc.Event, 64), make(chan error, 1)}
	t.Cleanup(cancel)
	go func() { w.done <- c.Watch(ctx, func(e rc.Event) { w.events <- e }) }()
	return w
}

func (w *watcher) next(t *testing.T, kind rc.EventKind, active bool) rc.Event {
	t.Helper()
	select {
	case e := <-w.events:
		if e.Kind != kind || e.Active != active || e.ID == "" {
			t.Fatalf("got %+v, want kind=%v active=%v", e, kind, active)
		}
		return e
	case err := <-w.done:
		t.Fatalf("watch ended early: %v", err)
		return rc.Event{}
	}
}

func TestSharedChildAndLateWatcher(t *testing.T) {
	a, trace := fake(t, "ok")
	c := a.Camera("yard")
	if c.Capabilities().RemoteWake || !errors.Is(c.Stream(t.Context(), rc.AllowWake, nil), rc.ErrUnsupported) || trace() != "" {
		t.Fatal("passive adapter opened a stream or started eagerly")
	}
	if err := a.Camera("unknown").Watch(t.Context(), nil); !errors.Is(err, rc.ErrDenied) {
		t.Fatal(err)
	}
	yard := start(t, c)
	yard.next(t, rc.Offline, true)
	yard.next(t, rc.Offline, false)
	yard.next(t, rc.Motion, true)
	if err := c.Watch(t.Context(), nil); !errors.Is(err, rc.ErrBusy) {
		t.Fatal(err)
	}
	gate := start(t, a.Camera("gate"))
	gate.next(t, rc.Offline, false)
	if e := gate.next(t, rc.Motion, true); e.ID != "m:startup" || e.At.IsZero() {
		t.Fatalf("missing startup event: %+v", e)
	}
	yard.cancel()
	if err := <-yard.done; !errors.Is(err, context.Canceled) || trace() != "start " {
		t.Fatalf("first cancellation stopped child: %v %q", err, trace())
	}
	gate.cancel()
	if err := <-gate.done; !errors.Is(err, context.Canceled) || trace() != "start stop " {
		t.Fatalf("last cancellation did not reap the child: %v %q", err, trace())
	}
}

func TestRecoverFromWorkerFailure(t *testing.T) {
	for _, action := range []string{"crash", "stall", "retry", "unassigned"} {
		t.Run(action, func(t *testing.T) {
			a, trace := fake(t, action)
			if action == "stall" {
				a.timeout = 500 * time.Millisecond
			}
			w := start(t, a.Camera("yard"))
			w.next(t, rc.Offline, true)
			first := w.next(t, rc.Offline, false)
			w.next(t, rc.Offline, true)
			if next := w.next(t, rc.Offline, false); next.ID == first.ID {
				t.Fatal("reused health ID on reconnect")
			}
			w.next(t, rc.Motion, true)
			w.cancel()
			if err := <-w.done; !errors.Is(err, context.Canceled) || strings.Count(trace(), "start") != 2 {
				t.Fatalf("recovery: %v %q", err, trace())
			}
		})
	}
}

func TestTraceOutputIsPrivateToEachChild(t *testing.T) {
	a, _ := fake(t, "retry")
	var outputs []*bytes.Buffer
	a.TraceOutput = func() io.Writer {
		b := new(bytes.Buffer)
		outputs = append(outputs, b)
		return b
	}
	w := start(t, a.Camera("yard"))
	w.next(t, rc.Offline, true)
	w.next(t, rc.Offline, false)
	w.next(t, rc.Offline, true)
	w.next(t, rc.Offline, false)
	w.cancel()
	<-w.done
	if len(outputs) != 2 {
		t.Fatalf("got %d child filters", len(outputs))
	}
	for _, b := range outputs {
		if strings.Count(b.String(), "timing") != 1 || strings.Contains(b.String(), "private") {
			t.Fatal("mixed child output streams")
		}
	}
}

func TestDeniedIsPermanent(t *testing.T) {
	a, trace := fake(t, "denied")
	for _, alias := range []string{"yard", "gate", "yard"} {
		if err := <-start(t, a.Camera(alias)).done; !errors.Is(err, rc.ErrDenied) {
			t.Fatalf("%s: %v", alias, err)
		}
	}
	if trace() != "start stop " {
		t.Fatalf("worker retried access denial: %q", trace())
	}
}

func TestProtocolBoundsAndDispatch(t *testing.T) {
	for _, data := range [][]byte{{}, {0, 1}, {0, 0, 0, 0}, {0, 1, 0, 1}, {0, 0, 0, 2, 1}, {0, 0, 0, 1, 0}} {
		if err := readMessage(bytes.NewReader(data), new(wire.Event)); err == nil {
			t.Fatalf("accepted invalid frame %v", data)
		}
	}
	if err := writeMessage(io.Discard, &wire.Init{Account: strings.Repeat("a", maxFrame)}); !errors.Is(err, rc.ErrInvalid) {
		t.Fatalf("oversize Init: %v", err)
	}
	a, _ := fake(t, "ok")
	for _, msg := range []*wire.Event{
		{Version: Version + 1, Kind: wire.Kind_HEARTBEAT},
		{Version: Version, Kind: wire.Kind_HEARTBEAT, Device: "yard"},
		{Version: Version, Kind: wire.Kind_ONLINE},
		{Version: Version, Kind: wire.Kind_UNKNOWN, Device: "yard"},
		{Version: Version, Kind: wire.Kind_MOTION, Device: "yard", Id: strings.Repeat("a", 129)},
	} {
		if err := a.dispatch(msg); !errors.Is(err, rc.ErrInvalid) {
			t.Fatalf("invalid event: %v, err %v", msg, err)
		}
	}
	sub := &subscription{events: make(chan rc.Event, 2), failed: make(chan error, 1)}
	a.devices["yard"].sub = sub
	for range 4 {
		if err := a.dispatch(&wire.Event{Version: Version, Kind: wire.Kind_MOTION, Device: "yard", Id: "same", AtMs: 123}); err != nil {
			t.Fatal(err)
		}
	}
	if len(sub.events) != 2 || len(sub.failed) != 1 || !errors.Is(<-sub.failed, rc.ErrOverflow) {
		t.Fatal("unbounded or silent overflow")
	}
	if x, y := <-sub.events, <-sub.events; x.ID != y.ID || x.At.UnixMilli() != 123 {
		t.Fatal("lost timestamp or duplicate delivery ID")
	}
}

func TestExternalViewPermissions(t *testing.T) {
	for _, tc := range []struct {
		allowlist []string
		remote    bool
		online    bool
	}{
		{nil, true, true},
		{[]string{"other"}, true, true},
		{[]string{"yard"}, false, true},
		{[]string{"yard"}, true, false},
	} {
		init := &wire.Init{Devices: []string{"yard"}, Settings: map[string]string{"followDevices": `["yard"]`}}
		a := NewStreaming("", nil, init, map[string]rc.Capabilities{"yard": {RemoteWake: tc.remote}}, tc.allowlist...)
		a.devices["yard"].online = tc.online
		for _, k := range []wire.Kind{wire.Kind_VIEW_START, wire.Kind_VIEW_END} {
			if err := a.dispatch(&wire.Event{Version: Version, Device: "yard", Kind: k}); !errors.Is(err, rc.ErrInvalid) {
				t.Fatalf("accepted unauthorized viewer event %v for %+v", k, tc)
			}
		}
	}
}

func TestExternalViewLevels(t *testing.T) {
	init := &wire.Init{Devices: []string{"yard"}}
	a := NewStreaming("", nil, init, map[string]rc.Capabilities{"yard": {RemoteWake: true}}, "yard")
	send := func(k wire.Kind) {
		t.Helper()
		if err := a.dispatch(&wire.Event{Version: Version, Device: "yard", Kind: k}); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a sibling camera having started the worker first.
	a.refs = 1
	send(wire.Kind_ONLINE)
	send(wire.Kind_VIEW_START)
	sub, err := a.subscribe(t.Context(), "yard")
	if err != nil {
		t.Fatal(err)
	}
	defer a.unsubscribe("yard")
	send(wire.Kind_VIEW_START)
	send(wire.Kind_VIEW_END)
	send(wire.Kind_VIEW_END)
	send(wire.Kind_VIEW_START)
	send(wire.Kind_OFFLINE)
	send(wire.Kind_ONLINE)
	send(wire.Kind_VIEW_START)
	a.disconnected(false)
	if a.devices["yard"].view.Active || len(sub.events) != 8 {
		t.Fatalf("stale or duplicate viewer events: %+v, queued %d", a.devices["yard"].view, len(sub.events))
	}
	w := watcher{events: sub.events, done: sub.failed}
	w.next(t, rc.Offline, false)
	first := w.next(t, rc.ExternalView, true)
	w.next(t, rc.ExternalView, false)
	if e := w.next(t, rc.ExternalView, true); e.ID == first.ID || e.At.IsZero() {
		t.Fatalf("reused or undated viewer start: %+v", e)
	}
	w.next(t, rc.Offline, true)
	w.next(t, rc.Offline, false)
	w.next(t, rc.ExternalView, true)
	w.next(t, rc.Offline, true)
}

func TestProxyAlarmsWithoutVideoAndReapsWorker(t *testing.T) {
	a, trace := fake(t, "ok")
	p, err := rc.Open(t.Context(), rc.Config{
		Cameras: map[string]rc.Camera{"yard": {Adapter: a.Camera("yard")}},
		Policy:  rc.Policy{AlarmTimeout: 500 * time.Millisecond, Interval: 20 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Wake("yard", time.Minute); !errors.Is(err, rc.ErrUnsupported) {
		t.Fatalf("passive source accepted wake: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var sleeping rc.Frame
	for {
		u, err := p.Snapshot("yard")
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("alarm test: %v, state %s, motion %v", err, u.State, u.Motion)
		}
		if u.Motion {
			if u.State != rc.Sleeping || len(u.Frame.JPEG) == 0 {
				t.Fatalf("unexpected motion state %q", u.State)
			}
			sleeping = u.Frame
		} else if sleeping.JPEG != nil {
			if u.State != rc.Sleeping || !bytes.Equal(u.Frame.JPEG, sleeping.JPEG) {
				t.Fatal("alarm timeout changed video")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := p.Close(); err != nil || trace() != "start stop " {
		t.Fatalf("worker not reaped on close: %v %q", err, trace())
	}
}

func TestDenialMessagesNeverEchoWorkerData(t *testing.T) {
	a := &Account{}
	for _, code := range []string{"credentials_invalid", "credentials_devices", "credentials_challenge", "credentials_rejected", "private vendor response"} {
		err := a.dispatch(&wire.Event{Version: Version, Kind: wire.Kind_DENIED, Id: code})
		if !errors.Is(err, rc.ErrDenied) || strings.Contains(err.Error(), code) {
			t.Fatal("unsafe denial")
		}
		var detail denial
		if errors.As(err, &detail) != strings.HasPrefix(code, "credentials_") {
			t.Fatal("unexpected denial reason")
		}
	}
}
