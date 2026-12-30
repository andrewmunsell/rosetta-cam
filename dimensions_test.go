package rosettacam

import (
	"encoding/hex"
	"testing"

	"rosettacam/internal/picture"
)

func TestSourceDimensions(t *testing.T) {
	// Parameter sets from solid-color libx264 and libx265 frames. The
	// 154x94 pictures are coded at 160x96 with a crop on both axes.
	const (
		avc  = "00000109f0000000016742c00ada0a3792b011000003000100000300140f1226a00000000168ce0fc8"
		hevc = "0000000140010c01ffff01600000030090000003000003001e959409" +
			"00000142010101600000030090000003000003001ea0142061c95965654a4c2f0168080000030008000003005040" +
			"000000014401c073c089"
		uhd = "00000001420101016000000300900000030000030096a001e020021c5965654a4c2f0168080000030008000003005040"
	)
	preview := picture.SlateAt("Camera", 360, 640)
	packet := func(codec Codec, data string) Frame {
		raw, err := hex.DecodeString(data)
		if err != nil {
			t.Fatal(err)
		}
		return Frame{JPEG: preview, Video: &VideoPacket{Codec: codec, Data: raw}}
	}
	for _, tc := range []struct {
		name  string
		frame Frame
		w, h  int
	}{
		{"portrait JPEG", Frame{JPEG: preview}, 360, 640},
		{"cropped AVC", packet(CodecH264, avc), 154, 94},
		{"cropped HEVC", packet(CodecH265, hevc), 154, 94},
		{"UHD HEVC", packet(CodecH265, uhd), 3840, 2160},
		{"missing SPS", packet(CodecH264, "000001419a3b10dffea78f88"), 0, 0},
		{"truncated AVC", packet(CodecH264, avc[:30]), 0, 0},
		{"truncated HEVC", packet(CodecH265, uhd[:30]), 0, 0},
		{"malformed primary SPS", packet(CodecH265, uhd[:30]+uhd), 0, 0},
		{"truncated JPEG", Frame{JPEG: preview[:10]}, 0, 0},
		{"oversized input", Frame{JPEG: picture.SlateAt("Wide", 4097, 128)}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w, h := sourceDimensions(tc.frame); w != tc.w || h != tc.h {
				t.Fatalf("got %dx%d, want %dx%d", w, h, tc.w, tc.h)
			}
		})
	}
}
