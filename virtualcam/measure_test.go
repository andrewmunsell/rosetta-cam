package virtualcam

import (
	"reflect"
	"testing"
	"time"

	rc "rosettacam"
)

func rateSample(seq int, pts, arrival time.Duration) rc.Update {
	return rc.Update{
		State: rc.Live, At: time.Unix(1, 0).Add(arrival),
		Frame: rc.Frame{Video: &rc.VideoPacket{Codec: rc.CodecH265, Sequence: uint64(seq), PTS: pts}},
	}
}

func TestRateMeterSourceClock(t *testing.T) {
	var m rateMeter
	for i := range 31 {
		// Three frames at a time. Arrival cadence differs from the camera
		// clock, which alternates 1ms and 132ms steps within each pair.
		pts := time.Duration(i/2*133+i%2) * time.Millisecond
		u := rateSample(i+1, pts, time.Duration(i/3)*300*time.Millisecond)
		got := m.observe(u)
		if i < 12 && got != 0 || i >= 12 && got != 15 {
			t.Fatalf("source frame %d: got %d fps", i, got)
		}
		u.Motion = true
		u.At = u.At.Add(50 * time.Millisecond)
		if m.observe(u) != got {
			t.Fatal("alarm counted as video")
		}
	}
	for _, state := range []rc.State{rc.Sleeping, rc.Waking, rc.Unavailable} {
		if m.observe(rc.Update{State: state}) != 15 {
			t.Fatalf("lost learned rate on %s", state)
		}
	}
	// A later pull at another rate cannot overwrite the first reading.
	for i := range 20 {
		d := time.Duration(i) * 100 * time.Millisecond
		got := m.observe(rateSample(i+32, d, d))
		if got != 15 {
			t.Fatalf("new session frame %d: got %d fps", i, got)
		}
	}
	if !reflect.DeepEqual(m, rateMeter{fps: 15}) {
		t.Fatal("locked meter retained measurement state")
	}
}

func TestRateMeterArrivalAndLimits(t *testing.T) {
	for _, tc := range []struct {
		step time.Duration
		want int
	}{
		{time.Second + time.Second/2, 1},
		{time.Second / 15, 15},
		{time.Second / 60, 30},
	} {
		var m rateMeter
		for i := range 25 {
			// The source provides no clock. Arrival timing jitters.
			arrival := time.Duration(i)*tc.step + time.Duration(i%3)*5*time.Millisecond
			if tc.want == 15 && i%12 == 6 {
				// Adjacent runs round to 14 and 16 fps independently.
				arrival += 20 * time.Millisecond
			}
			got := m.observe(rateSample(i+1, 0, arrival))
			if i >= 12 && got != tc.want {
				t.Fatalf("step %s: got %d, want %d", tc.step, got, tc.want)
			}
		}
	}
}

func TestRateMeterWaitsForStableInputThenLocks(t *testing.T) {
	var m rateMeter
	var stamp time.Duration
	for i := range 49 {
		step := time.Millisecond // buffered frames arriving together
		switch {
		case i > 30:
			step = 50 * time.Millisecond // sustained change after lock
		case i > 18:
			step = 100 * time.Millisecond // two matching 10 fps runs
		case i > 12:
			step = 85 * time.Millisecond // unstable startup
		}
		stamp += step
		got := m.observe(rateSample(i+1, stamp, stamp))
		if i < 30 && got != 0 || i >= 30 && got != 10 {
			t.Fatalf("frame %d: got %d fps", i, got)
		}
	}
}

func TestRateMeterReset(t *testing.T) {
	for _, edge := range []string{"sleep", "packet loss", "stall", "clock reset", "codec switch"} {
		t.Run(edge, func(t *testing.T) {
			var m rateMeter
			for i := range 40 {
				step := time.Duration(i) * 100 * time.Millisecond
				u := rateSample(i+1, step, step)
				switch edge {
				case "sleep":
					if i%8 == 0 {
						m.observe(rc.Update{State: rc.Sleeping})
					}
				case "packet loss":
					u.Frame.Video.Sequence += uint64(i / 8)
				case "stall":
					u.At = u.At.Add(time.Duration(i/8) * 3 * time.Second)
				case "clock reset":
					u.Frame.Video.PTS = step % (800 * time.Millisecond)
				case "codec switch":
					if i/8%2 == 1 {
						u.Frame.Video.Codec = rc.CodecH264
					}
				}
				if got := m.observe(u); got != 0 {
					t.Fatalf("combined discontinuous samples into %d fps", got)
				}
			}
		})
	}
}

func TestRateMeterJPEG(t *testing.T) {
	var m rateMeter
	for i := range 60 {
		// Ten policy ticks per second, five distinct images per second.
		u := rc.Update{State: rc.Live, At: time.Unix(1, 0).Add(time.Duration(i) * 100 * time.Millisecond)}
		u.Frame.JPEG = []byte{byte(i / 2)}
		if got := m.observe(u); i >= 24 && got != 5 {
			t.Fatalf("JPEG tick %d: got %d fps", i, got)
		}
		if i >= 24 && !reflect.DeepEqual(m, rateMeter{fps: 5}) {
			t.Fatal("meter retained the JPEG or continued measuring after lock")
		}
	}
}
