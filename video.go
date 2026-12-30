package rosettacam

import (
	"bytes"
	"context"
	"time"
)

// SnapshotFromStream captures DefaultQuality using CameraAdapter.Stream.
// For named inputs call samples.Observe with the actual quality instead.
// After the first usable picture only an unmeasured automatic
// input needs additional frames. Keep the picture even if timing stalls.
func SnapshotFromStream(ctx context.Context, camera CameraAdapter, samples StreamSamples) (Frame, error) {
	pull, stop := context.WithCancel(ctx)
	defer stop()
	var still Frame
	var timer *time.Timer
	err := camera.Stream(pull, AllowWake, func(f Frame) {
		if pull.Err() != nil {
			return
		}
		if timer != nil {
			if !samples.Observe(DefaultQuality, f) {
				stop()
			}
			return
		}
		var ok bool
		if still, ok = stillPicture(f); !ok {
			return
		}
		// The first picture is already validated. Only keep the pull
		// open if this input needs its initial rate measurement.
		m := samples.inputs[DefaultQuality]
		if m == nil || !m.observe(still, time.Now(), f.Video == nil || still.Video != nil) {
			stop()
			return
		}
		// Two six-interval samples at 1 fps, leaving time for shutdown.
		budget := 13 * time.Second
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)-250*time.Millisecond)
		}
		timer = time.AfterFunc(budget, stop)
	})
	if timer != nil {
		timer.Stop()
	}
	if ctx.Err() != nil {
		return Frame{}, ctx.Err()
	}
	if still.Video != nil || len(still.JPEG) != 0 {
		return still, nil
	}
	if err == nil {
		err = ErrUnavailable
	}
	return Frame{}, err
}

func stillPicture(f Frame) (Frame, bool) {
	if f.Video != nil {
		if key, valid := inspectVideo(f.Video); key && valid {
			v := *f.Video
			v.Keyframe = true
			return Frame{Video: &v}, true
		}
	}
	if len(f.JPEG) != 0 && validFrame(f) {
		return Frame{JPEG: f.JPEG}, true
	}
	return Frame{}, false
}

// MaxVideoPacketSize is the maximum encoded size of one access unit.
const MaxVideoPacketSize = 8 << 20

// inspectVideo checks Annex B framing, picture boundaries and the parameter
// sets needed to start decoding. The media worker validates the compressed
// picture itself. Only access units with one complete picture are supported.
func inspectVideo(v *VideoPacket) (key, valid bool) {
	if len(v.Data) > MaxVideoPacketSize || v.Codec != CodecH264 && v.Codec != CodecH265 {
		return false, false
	}
	start := []byte{0, 0, 1}
	i := bytes.Index(v.Data, start)
	if i < 0 || len(bytes.TrimLeft(v.Data[:i], "\x00")) != 0 {
		return false, false
	}
	data := v.Data[i+len(start):]
	var vps, sps, pps, picture bool
	for count := 0; ; count++ {
		nal, rest, more := bytes.Cut(data, start)
		nal = bytes.TrimRight(nal, "\x00")
		if count >= 256 || len(nal) < 2 || nal[0]&0x80 != 0 {
			return false, false
		}
		var slice, random, first bool
		if v.Codec == CodecH264 {
			switch typ := nal[0] & 31; typ {
			case 1, 5:
				// first_mb_in_slice == 0 has a one-bit Exp-Golomb code.
				slice, random, first = true, typ == 5, nal[1]&0x80 != 0
			case 7:
				sps = len(nal) >= 5
			case 8:
				pps = len(nal) >= 3
			case 6, 9, 10, 11, 12: // SEI, delimiter, end markers, filler
			default:
				return false, false
			}
		} else {
			if len(nal) < 3 || nal[1]&7 == 0 { // nuh_temporal_id_plus1
				return false, false
			}
			typ := nal[0] >> 1
			switch {
			case typ <= 9 || typ >= 16 && typ <= 21:
				// HEVC BLA, IDR and CRA are random access pictures.
				slice, random, first = true, typ >= 16, nal[2]&0x80 != 0
			case typ == 32:
				vps = len(nal) >= 6
			case typ == 33:
				sps = len(nal) >= 6
			case typ == 34:
				pps = len(nal) >= 4
			case typ >= 35 && typ <= 40: // delimiter, end markers, filler, SEI
			default:
				return false, false
			}
		}
		if slice {
			if first == picture || picture && random != key {
				return false, false // lost first slice or multiple pictures
			}
			if random && (!sps || !pps || v.Codec == CodecH265 && !vps) {
				return false, false
			}
			key, picture = random, true
		}
		if !more {
			return key, picture
		}
		data = rest
	}
}
