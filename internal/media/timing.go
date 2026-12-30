package media

import (
	"bytes"
	"math/bits"
	"reflect"
	"slices"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

// variableTiming is only for complete IDRs from our baseline H.264 workers.
// Keep the decoder's nominal clock but allow the interval between pictures
// to vary. Other readers can still use the original immutable access unit.
func variableTiming(au h264.AnnexB) (h264.AnnexB, bool) {
	sps := -1
	var pps, idr bool
	for i, nal := range au {
		if len(nal) < 2 || nal[0]&0x80 != 0 {
			return au, false
		}
		switch h264.NALUType(nal[0] & 31) {
		case h264.NALUTypeSPS:
			if sps >= 0 || nal[0]&0x60 == 0 {
				return au, false
			}
			sps = i
		case h264.NALUTypePPS:
			if sps < 0 || pps || nal[0]&0x60 == 0 {
				return au, false
			}
			pps = true
		case h264.NALUTypeIDR:
			if !pps || nal[0]&0x60 == 0 {
				return au, false
			}
			idr = true // an encoder may split an IDR into several slices
		case h264.NALUTypeAccessUnitDelimiter, h264.NALUTypeSEI, h264.NALUTypeFillerData:
		default:
			return au, false
		}
	}
	if !idr {
		return au, false
	}
	nal, ok := variableSPS(au[sps])
	if !ok {
		return au, false
	}
	out := slices.Clone(au)
	out[sps] = nal
	return out, true
}

func variableSPS(nal []byte) ([]byte, bool) {
	var sps h264.SPS
	if sps.Unmarshal(nal) != nil || sps.ProfileIdc != 66 || !sps.FrameMbsOnlyFlag {
		return nil, false
	}
	rbsp := h264.EmulationPreventionRemove(nal[1:])
	last := rbsp[len(rbsp)-1]
	if last == 0 || !bytes.Equal(escapeSPS(nal[0], rbsp), nal) {
		return nil, false
	}
	v := sps.VUI
	if v == nil {
		return bytes.Clone(nal), true
	}
	if v.NalHRD != nil || v.VclHRD != nil {
		return nil, false // HRD also specifies buffering and removal times
	}
	if v.TimingInfo == nil {
		return bytes.Clone(nal), true
	}
	if v.TimingInfo.NumUnitsInTick == 0 || v.TimingInfo.TimeScale == 0 {
		return nil, false
	}

	// In H.264 Annex E, after fixed_frame_rate_flag come four flags
	// (NAL HRD, VCL HRD, pic_struct, restrictions), optional restriction
	// fields, and rbsp_trailing_bits. Count back from the stop bit.
	stop := 8*len(rbsp) - bits.TrailingZeros8(last) - 1
	pos := stop - 4 - 1
	if r := v.BitstreamRestriction; r != nil {
		pos-- // motion_vectors_over_pic_boundaries_flag
		for _, n := range [...]uint32{
			r.MaxBytesPerPicDenom, r.MaxBitsPerMbDenom, r.Log2MaxMvLengthHorizontal,
			r.Log2MaxMvLengthVertical, r.MaxNumReorderFrames, r.MaxDecFrameBuffering,
		} {
			pos -= 2*bits.Len64(uint64(n)+1) - 1 // unsigned Exp-Golomb code
		}
	}
	if pos < 65 {
		return nil, false
	}
	// Toggle once and verify the exact field, even when the encoder already
	// allowed variable timing. The SPS parser doesn't consume trailing bits.
	rbsp[pos/8] ^= 0x80 >> (pos % 8)
	changed := escapeSPS(nal[0], rbsp)
	v.TimingInfo.FixedFrameRateFlag = !v.TimingInfo.FixedFrameRateFlag
	var check h264.SPS
	if check.Unmarshal(changed) != nil || !reflect.DeepEqual(check, sps) {
		return nil, false
	}
	if v.TimingInfo.FixedFrameRateFlag {
		return bytes.Clone(nal), true
	}
	return changed, true
}

// Changing even one bit can create or remove a start-code emulation.
func escapeSPS(header byte, rbsp []byte) []byte {
	out := make([]byte, 1, len(rbsp)+4)
	out[0] = header
	for _, b := range rbsp {
		if n := len(out); b <= 3 && n >= 3 && out[n-2] == 0 && out[n-1] == 0 {
			out = append(out, 3)
		}
		out = append(out, b)
	}
	return out
}
