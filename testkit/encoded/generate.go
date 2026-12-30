// Package encoded supplies short, reproducible H.264 and HEVC inputs and a
// manually controlled, self-waking camera for tests. It needs no vendor SDK.
package encoded

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	rc "rosettacam"
)

// Generate uses FFmpeg to make one second of moving test bars with a central
// gray patch. Distinct markers identify the active clip after transcoding.
// Each access unit includes an AUD. The first has parameter sets and an IDR.
// No B-frames are used, so decode and presentation times are identical.
func Generate(ctx context.Context, codec rc.Codec, width, height, fps int, marker uint8) ([]rc.VideoPacket, error) {
	if min(width, height) < 64 || min(width, height) > 2160 || max(width, height) > 3840 ||
		width%2 != 0 || height%2 != 0 || fps < 1 || fps > 60 {
		return nil, rc.ErrInvalid
	}
	frames := strconv.Itoa(fps)
	params := "bframes=0:keyint=" + frames + ":scenecut=0:aud=1:repeat-headers=1"
	var encoder, option, format string
	switch codec {
	case rc.CodecH264:
		encoder, option, format = "libx264", "-x264-params", "h264"
	case rc.CodecH265:
		encoder, option, format = "libx265", "-x265-params", "hevc"
		params += ":log-level=error:pools=none:frame-threads=1"
	default:
		return nil, rc.ErrUnsupported
	}
	source := fmt.Sprintf("testsrc2=size=%dx%d:rate=%d", width, height, fps)
	patch := fmt.Sprintf("drawbox=x=iw/4:y=ih/4:w=iw/2:h=ih/2:color=0x%02x%02x%02x:t=fill", marker, marker, marker)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", source, "-vf", patch, "-frames:v", frames, "-pix_fmt", "yuv420p",
		"-c:v", encoder, "-threads", "1", "-preset", "ultrafast", option, params, "-f", format, "pipe:1")
	cmd.Env = []string{"LC_ALL=C"}
	var log strings.Builder
	cmd.Stderr = &log
	data, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("generate %s: %w: %s", codec, err, strings.TrimSpace(log.String()))
	}
	units := delimit(data, codec)
	if len(units) != fps {
		return nil, fmt.Errorf("%s produced %d access units, expected %d", codec, len(units), fps)
	}
	packets := make([]rc.VideoPacket, fps)
	for i, unit := range units {
		ts := time.Duration(i) * time.Second / time.Duration(fps)
		packets[i] = rc.VideoPacket{Codec: codec, Data: unit, Keyframe: i == 0, PTS: ts, DTS: ts}
	}
	return packets, nil
}

// The encoder inserts an access unit delimiter before each picture. Include
// the last access unit only after the encoder has exited successfully.
func delimit(data []byte, codec rc.Codec) [][]byte {
	var units [][]byte
	start := -1
	for off := 0; off < len(data); {
		pos := bytes.Index(data[off:], []byte{0, 0, 1})
		if pos < 0 || off+pos+3 >= len(data) {
			break
		}
		pos += off
		header := data[pos+3]
		off = pos + 4
		if codec == rc.CodecH264 && header&31 != 9 || codec == rc.CodecH265 && (header>>1)&63 != 35 {
			continue
		}
		if pos > 0 && data[pos-1] == 0 {
			pos--
		}
		if start >= 0 {
			units = append(units, data[start:pos:pos])
		}
		start = pos
	}
	if start >= 0 {
		units = append(units, data[start:len(data):len(data)])
	}
	return units
}
