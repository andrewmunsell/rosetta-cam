package rosettacam

import (
	"bytes"
	"image/jpeg"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

// sourceDimensions reads the visible image size of a validated camera frame.
// A JPEG accompanying compressed video is only a preview. Missing or invalid
// metadata leaves the input unmeasured for the next picture.
func sourceDimensions(f Frame) (width, height int) {
	if f.Video != nil {
		width, height = videoDimensions(f.Video)
	} else {
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(f.JPEG))
		if err != nil {
			return 0, 0
		}
		width, height = cfg.Width, cfg.Height
	}
	// Match the native decoder's input bounds. This also rejects invalid
	// crop offsets that underflow the unsigned dimensions in the SPS.
	if min(width, height) <= 0 || max(width, height) > 4096 || width*height > 4096*2304 {
		return 0, 0
	}
	return width, height
}

func videoDimensions(v *VideoPacket) (int, int) {
	// Stop at the SPS. The remaining picture can span many large slices.
	// Split on the short Annex B start code and strip any extra zero bytes.
	for nal := range bytes.SplitSeq(v.Data, []byte{0, 0, 1}) {
		nal = bytes.TrimRight(nal, "\x00")
		if len(nal) == 0 {
			continue
		}
		switch {
		case v.Codec == CodecH264 && h264.NALUType(nal[0]&31) == h264.NALUTypeSPS:
			var sps h264.SPS
			if len(nal) > 64<<10 || sps.Unmarshal(nal) != nil || sps.ChromaFormatIdc > 3 ||
				sps.PicWidthInMbsMinus1 >= 256 || sps.PicHeightInMapUnitsMinus1 >= 256 {
				return 0, 0
			}
			if c := sps.FrameCropping; c != nil && max(c.LeftOffset, c.RightOffset, c.TopOffset, c.BottomOffset) > 4096 {
				return 0, 0
			}
			return sps.Width(), sps.Height()
		case v.Codec == CodecH265 && h265.NALUType(nal[0]>>1) == h265.NALUType_SPS_NUT:
			var sps h265.SPS
			if len(nal) > 64<<10 || sps.Unmarshal(nal) != nil || sps.ChromaFormatIdc > 3 ||
				max(sps.PicWidthInLumaSamples, sps.PicHeightInLumaSamples) > 4096 {
				return 0, 0
			}
			if c := sps.ConformanceWindow; c != nil && max(c.LeftOffset, c.RightOffset, c.TopOffset, c.BottomOffset) > 4096 {
				return 0, 0
			}
			return sps.Width(), sps.Height()
		}
	}
	return 0, 0
}
