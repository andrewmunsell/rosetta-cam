package rosettacam

import (
	"testing"
	"time"

	"rosettacam/internal/picture"
)

func rateSample(pts, arrival time.Duration) (Frame, time.Time) {
	return Frame{Video: &VideoPacket{Codec: CodecH265, PTS: pts}}, time.Unix(1, 0).Add(arrival)
}

func TestRateMeterSourceClock(t *testing.T) {
	var m rateMeter
	for i := range 31 {
		// Three frames at a time. Arrival cadence differs from the camera
		// clock, which alternates 1ms and 132ms steps within each pair.
		pts := time.Duration(i/2*133+i%2) * time.Millisecond
		got := m.observe(rateSample(pts, time.Duration(i/3)*300*time.Millisecond))
		if i < 12 && got != 0 || i >= 12 && got != 15 {
			t.Fatalf("source frame %d: got %d fps", i, got)
		}
	}
	// A later pull at another rate cannot overwrite the first reading.
	m.reset()
	for i := range 20 {
		d := time.Duration(i) * 100 * time.Millisecond
		got := m.observe(rateSample(d, d))
		if got != 15 {
			t.Fatalf("new session frame %d: got %d fps", i, got)
		}
	}
	if m != (rateMeter{fps: 15}) {
		t.Fatal("locked meter retained measurement state")
	}
}

func TestRateMeterReorderedVideo(t *testing.T) {
	var m rateMeter
	for i, pts := range []int{0, 3, 1, 2, 6, 4, 5, 9, 7, 8, 12, 10, 11} {
		// Camera output is 25 fps. Transport delivers bursts and the two
		// B-frames following each reference have earlier display times.
		frame, at := rateSample(time.Duration(pts)*40*time.Millisecond, time.Duration(i/3)*300*time.Millisecond)
		frame.Video.DTS = time.Duration(i-1) * 40 * time.Millisecond
		if got := m.observe(frame, at); i < 12 && got != 0 || i == 12 && got != 25 {
			t.Fatalf("decode position %d: got %d fps", i, got)
		}
	}
}

func TestRateMeterArrivalAndLimits(t *testing.T) {
	for _, tc := range []struct {
		step time.Duration
		want int
	}{
		{time.Second + time.Second/2, 1},
		{time.Second / 15, 15},
		{time.Second / 60, 60},
	} {
		var m rateMeter
		for i := range 25 {
			// The source provides no clock. Arrival timing jitters.
			arrival := time.Duration(i)*tc.step + time.Duration(i%3)*5*time.Millisecond
			if tc.want == 15 && i%12 == 6 {
				// Adjacent runs round to 14 and 16 fps independently.
				arrival += 20 * time.Millisecond
			}
			got := m.observe(rateSample(0, arrival))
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
		got := m.observe(rateSample(stamp, stamp))
		if i < 30 && got != 0 || i >= 30 && got != 10 {
			t.Fatalf("frame %d: got %d fps", i, got)
		}
	}
}

func TestRateMeterReset(t *testing.T) {
	for _, edge := range []string{"reset", "stall", "clock reset", "codec switch", "JPEG switch"} {
		t.Run(edge, func(t *testing.T) {
			var m rateMeter
			for i := range 40 {
				step := time.Duration(i) * 100 * time.Millisecond
				frame, at := rateSample(step, step)
				switch edge {
				case "reset":
					if i%8 == 0 {
						m.reset()
					}
				case "stall":
					at = at.Add(time.Duration(i/8) * 3 * time.Second)
				case "clock reset":
					frame.Video.PTS = step % (800 * time.Millisecond)
				case "codec switch":
					if i/8%2 == 1 {
						frame.Video.Codec = CodecH264
					}
				case "JPEG switch":
					if i/8%2 == 1 {
						frame = Frame{JPEG: []byte("static")}
					}
				}
				if got := m.observe(frame, at); got != 0 {
					t.Fatalf("combined discontinuous samples into %d fps", got)
				}
			}
		})
	}
}

func TestRateMeterIdenticalJPEG(t *testing.T) {
	var m rateMeter
	frame := Frame{JPEG: []byte("static")}
	for i := range 13 {
		at := time.Unix(1, 0).Add(time.Duration(i) * 200 * time.Millisecond)
		if got := m.observe(frame, at); i < 12 && got != 0 || i == 12 && got != 5 {
			t.Fatalf("JPEG callback %d: got %d fps", i, got)
		}
	}
}

func TestMaximumResolutionAndRateShareSampleWindow(t *testing.T) {
	// The first run of timestamps is unstable. The largest picture arrives
	// after the nominal 13 frames but before the actual rate lock.
	m := streamMeter{pending: MeasureFrameRate | MeasureResolution}
	var stamp time.Duration
	for i := range 32 {
		stamp += 100 * time.Millisecond
		if i < 7 {
			stamp += 100 * time.Millisecond
		}
		w, h := 320, 180
		switch i {
		case 14:
			w, h = 640, 400
		case 16:
			w, h = 800, 240 // wider, fewer pixels
		case 23:
			w, h = 1280, 720 // after lock
		}
		m.observe(Frame{JPEG: picture.SlateAt("Source", w, h)}, time.Unix(1, 0).Add(stamp), true)
		if i < 18 && (m.measured.Width != 0 || m.measured.FPS != 0) || i >= 18 && (m.measured.Width != 640 || m.measured.Height != 400 || m.measured.FPS != 10) {
			t.Fatalf("frame %d: got %+v", i, m.measured)
		}
	}
}
