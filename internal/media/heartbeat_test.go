package media

import (
	"bytes"
	"image/jpeg"
	"os"
	"os/exec"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
	"rosettacam/internal/picture"
)

// An image replacement and a reader changing timing mid-second both need
// fresh keyframes. Neither should move the next one-second boundary.
func TestStatusHeartbeatClock(t *testing.T) {
	for fps := 1; fps <= MaxFPS; fps++ {
		var card statusCard
		for side := range card {
			loop := make([]h264.AnnexB, fps)
			for i := range loop {
				loop[i] = h264.AnnexB{{byte(side), byte(i)}}
			}
			card[side] = statusPhase{loop: loop, sparse: loop[0]}
		}
		other := card
		var status statusCadence
		var clock timeline90k
		for tick := range 6 * fps {
			current := &card
			if tick >= fps+fps/2 {
				current = &other
			}
			sparse := tick >= 2*fps+fps/2 && tick < 4*fps+fps/2
			restart := tick%fps == 0 || current != status.card || sparse != status.requested
			pts := clock.next(fps)
			frame := status.next(current, sparse)
			if sparse && !restart {
				if frame != nil {
					t.Fatalf("%d fps: extra frame at %d", fps, pts)
				}
				continue
			}
			if len(frame) != 1 || frame[0][0] != byte(pts/90000%2) || (frame[0][1] == 0) != restart {
				t.Fatalf("%d fps: unexpected phase or keyframe at %d: %v", fps, pts, frame)
			}
		}
	}
}

func TestDisabledActivityIndicator(t *testing.T) {
	requireWorker(t)
	k := profile{Config: small, backend: "software", status: StatusOptions{DisableActivityIndicator: true}}
	cards, err := prepare(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	check := func(card *statusCard) {
		t.Helper()
		if &card[0].jpeg[0] != &card[1].jpeg[0] || &card[0].loop[0] != &card[1].loop[0] {
			t.Fatal("disabled indicator should reuse a single encoded image")
		}
		for _, dynamic := range []bool{false, true} {
			var clock statusCadence
			for tick := range 2 * card.fps() {
				frame := clock.next(card, dynamic)
				if (frame != nil) != (!dynamic || tick%card.fps() == 0) {
					t.Fatalf("incorrect timing at tick %d, dynamic=%v", tick, dynamic)
				}
			}
		}
	}
	for state, card := range cards {
		check(card)
		if !bytes.Equal(card[0].jpeg, picture.SlateAt(statusLabels[state], k.Width, k.Height)) {
			t.Fatalf("%s still contains the indicator", state)
		}
	}
	pair, err := buildViewCards(t.Context(), k, solidJPEG(t, 180), false, "SINCE 19:00")
	if err != nil {
		t.Fatal(err)
	}
	check(&pair.sleeping)
	check(&pair.waking)
	k.FPS = 15
	retimed, err := pair.retime(t.Context(), k, false)
	if err != nil {
		t.Fatal(err)
	}
	check(&retimed.sleeping)
	check(&retimed.waking)
}

// Decode the actual compressed pictures, including transitions between
// generic and personalized cards. No playback worker or wall timer needed.
func TestStatusHeartbeatPictures(t *testing.T) {
	requireWorker(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	for _, fps := range []int{1, 5, 15, 29, 30, 60} {
		k := profile{Config: small, backend: "software", status: StatusOptions{CameraName: "Hall"}}
		k.FPS = fps
		if device := os.Getenv("ROSETTA_INTEL_TEST"); device != "" {
			k.backend, k.device = "intel", device
		}
		generic, err := prepare(t.Context(), k)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := buildViewCards(t.Context(), k, picture.Live("yard", 1), false, "SINCE 19:00")
		if err != nil {
			t.Fatal(err)
		}
		cards := []*statusCard{generic[rc.Sleeping], generic[rc.Waking], generic[rc.Unavailable], &pair.sleeping, &pair.waking}
		// Decode a recalibrated pair too. Both phases must use their own
		// cached JPEG without changing the previous pair or its snapshots.
		if fps == 15 {
			old := k
			old.FPS = 10
			original, err := buildViewCards(t.Context(), old, picture.Live("yard", 2), false, "SINCE 19:01")
			if err != nil {
				t.Fatal(err)
			}
			retimed, err := original.retime(t.Context(), k, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, state := range []rc.State{rc.Sleeping, rc.Waking} {
				before, after := original.forState(state), retimed.forState(state)
				for side := range after {
					if len(before[side].loop) != old.FPS || len(after[side].loop) != fps ||
						&before[side].jpeg[0] != &after[side].jpeg[0] {
						t.Fatalf("retime changed %s phase %d snapshot or failed to separate loops", state, side)
					}
				}
				cards = append(cards, after)
			}
		}
		for _, sparse := range []bool{false, true} {
			var video bytes.Buffer
			var status statusCadence
			var sides []int
			for _, card := range cards {
				for tick := range 2 * fps {
					side := tick / fps
					au := status.next(card, sparse)
					if tick%fps == 0 {
						snap, err := jpeg.Decode(bytes.NewReader(card[side].jpeg))
						if err != nil {
							t.Fatal(err)
						}
						left, _, _, _ := snap.At(291, 22).RGBA()
						right, _, _, _ := snap.At(297, 22).RGBA()
						checkBlocks(t, side, byte(left>>8), byte(right>>8))
						_, light, _, _ := snap.At(23, 25).RGBA()
						_, dark, _, _ := snap.At(24, 25).RGBA()
						checkName(t, byte(light>>8), byte(dark>>8))
					}
					if len(au) == 0 {
						if !sparse || tick%fps == 0 {
							t.Fatal("missing picture")
						}
						continue
					}
					data, err := au.Marshal()
					if err != nil {
						t.Fatal(err)
					}
					video.Write(data)
					sides = append(sides, side)
				}
			}
			cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-xerror",
				"-threads", "1", "-f", "h264", "-i", "pipe:0", "-vf", "crop=300:8:0:20",
				"-fps_mode", "passthrough", "-threads", "1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
			cmd.Stdin = &video
			decoded, err := cmd.Output()
			const frameSize = 300 * 8
			if err != nil || len(decoded) != frameSize*len(sides) {
				t.Fatalf("%d fps sparse=%t, decoded %d/%d: %v", fps, sparse, len(decoded)/frameSize, len(sides), err)
			}
			for i, side := range sides {
				strip := decoded[i*frameSize:]
				checkBlocks(t, side, strip[2*300+291], strip[2*300+297])
				checkName(t, strip[5*300+23], strip[5*300+24])
			}
		}
	}
}

// At 320×180, the first stroke of H starts at (23,23). Keep it dimmer
// than the white title but distinct from its dark outline.
func checkName(t *testing.T, light, dark byte) {
	t.Helper()
	if light < 135 || light > 225 || int(light)-int(dark) < 90 {
		t.Fatalf("unexpected camera name contrast, stroke=%d edge=%d", light, dark)
	}
}

func checkBlocks(t *testing.T, side int, left, right byte) {
	t.Helper()
	diff := int(left) - int(right)
	if side == 0 && diff < 65 || side == 1 && diff > -65 {
		t.Fatalf("expected bright block %d, got left=%d right=%d", side, left, right)
	}
}
