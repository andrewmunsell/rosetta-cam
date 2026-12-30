package media

import (
	"bytes"
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"rosettacam/internal/picture"
)

func TestVariableTiming(t *testing.T) {
	// Baseline 320x180 SPS fixtures with varied VUI suffixes.
	au := func(sps string) h264.AnnexB {
		b, err := hex.DecodeString(sps)
		if err != nil {
			t.Fatal(err)
		}
		return h264.AnnexB{b, {0x68, 0xce, 0x3c, 0x80}, {0x65, 0x88, 0x84}}
	}
	const (
		fixed    = "6742c00dda05067e7840000003004000000521"
		variable = "6742c00dda05067e7840000003004000000501"
		noTiming = "6742c00dda05067e7802"
		noVUI    = "6742c00dda05067e74"
		hrd      = "6742c00dda05067e7840000003004000000538070000030080"
	)
	for in, want := range map[string]string{fixed: variable, variable: variable, noTiming: noTiming, noVUI: noVUI} {
		original := au(in)
		got, ok := variableTiming(original)
		if !ok || !reflect.DeepEqual(got, au(want)) {
			t.Fatalf("input %s: got %x, ok=%v", in, got, ok)
		}
		got[0][0] = 0
		got[1] = nil
		if !reflect.DeepEqual(original, au(in)) {
			t.Fatal("changed shared stream or cached SPS")
		}
	}
	var params h264.SPS
	if params.Unmarshal(au(hrd)[0]) != nil || params.VUI.NalHRD == nil {
		t.Fatal("invalid HRD fixture")
	}
	for name, input := range map[string]h264.AnnexB{
		"no data":          nil,
		"empty NAL":        append(au(fixed), nil),
		"missing SPS":      au(fixed)[1:],
		"missing PPS":      {au(fixed)[0], au(fixed)[2]},
		"missing IDR":      au(fixed)[:2],
		"mixed slices":     append(au(fixed), []byte{0x41, 0x80}),
		"two SPS":          append(au(fixed), au(variable)[0]),
		"truncated":        au(fixed[:24]),
		"missing stop bit": au(fixed[:len(fixed)-2] + "20"),
		"extra data":       au(fixed + "80"),
		"HRD":              au(hrd),
	} {
		before := make(h264.AnnexB, len(input))
		for i, nal := range input {
			before[i] = bytes.Clone(nal)
		}
		got, ok := variableTiming(input)
		if ok || !reflect.DeepEqual(got, input) || len(input) > 0 && !reflect.DeepEqual(input, before) {
			t.Errorf("%s: malformed or unsupported input accepted or changed", name)
		}
	}
}

func TestVariableTimingWorker(t *testing.T) {
	requireWorker(t)
	card, err := encodeCard(t.Context(), profile{Config: small, backend: "software"}, picture.RenderSlate("Camera sleeping", small.Width, small.Height))
	if err != nil {
		t.Fatal(err)
	}
	frames := card[0].loop
	if _, ok := variableTiming(frames[1]); ok {
		t.Fatal("accepted a P frame")
	}
	wire, err := frames[0].Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := variableTiming(frames[0])
	if !ok {
		t.Fatal("rejected software IDR")
	}
	after, err := frames[0].Marshal()
	if err != nil || !bytes.Equal(wire, after) {
		t.Fatal("original access unit changed")
	}
	var sps h264.SPS
	for i, nal := range got {
		if h264.NALUType(nal[0]&31) == h264.NALUTypeSPS {
			if err := sps.Unmarshal(nal); err != nil {
				t.Fatal(err)
			}
		} else if !bytes.Equal(nal, frames[0][i]) {
			t.Fatal("changed picture data")
		}
	}
	if sps.VUI == nil || sps.VUI.TimingInfo == nil || sps.VUI.TimingInfo.FixedFrameRateFlag ||
		sps.FPS() != float64(small.FPS) || sps.Width() != small.Width || sps.Height() != small.Height {
		t.Fatalf("unexpected SPS %+v", sps)
	}
	if again, ok := variableTiming(got); !ok || !reflect.DeepEqual(got, again) {
		t.Fatal("rewriting timing twice changed the IDR")
	}
}
