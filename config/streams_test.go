package config_test

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/config"
)

func TestStreamSelections(t *testing.T) {
	t.Setenv("PATH", "") // validation must not generate clips or start camera workers
	sample, err := os.ReadFile("../examples/streams.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(sample)
	load := func(data string, want ...string) {
		t.Helper()
		p, err := config.Load(writeConfig(t, data))
		if err != nil {
			t.Fatal(err)
		}
		r := p.Config.Recorders["yard-device"]
		if !slices.Equal(r.Qualities, want) || r.AllowDemand {
			t.Fatalf("sources: %v, allowDemand=%v", r.Qualities, r.AllowDemand)
		}
	}
	load(doc, "high", "medium", "low")
	load(strings.Replace(doc, "mainStream: detail", "mainStream: preview", 1), "low", "high", "medium")
	load(strings.Replace(doc, "sourceQuality: low", "sourceQuality: medium", 1), "high", "medium")
	for _, change := range [][2]string{
		{"mainStream: detail", "mainStream: missing"},
		{"mainStream: detail", ""},
		{"sourceQuality: high", "sourceQuality: ultra"},
		{"sourceQuality: high", "sourceQuality: low, width: 123"},
		{"sourceQuality: high", "sourceQualty: low"},
		{"codec: h264", "codec: jpeg"},
		{"preview: {sourceQuality: low}", "detail: {sourceQuality: medium}"},
		{"mainStream: detail", "video: {fps: 10}\n      mainStream: detail"},
	} {
		if _, err := config.Load(writeConfig(t, strings.Replace(doc, change[0], change[1], 1))); !errors.Is(err, rc.ErrInvalid) {
			t.Errorf("accepted %q: %v", change[1], err)
		}
	}

	eufy := strings.Replace(withEufy, "device: yard", "device: yard, liveVideo: true", 1) + `  yard-device:
    type: onvif
    cameras: [garden]
    onvif:
      advertisedHost: 192.0.2.1
      username: recorder
      passwordFile: /run/secrets/viewer
      mainStream: recording
      streams:
        recording: {width: 1280, height: 720, fps: 10, bitrateKbps: 1500}
        grid: {width: 640, height: 360, fps: 5, bitrateKbps: 450}
`
	load(eufy, rc.DefaultQuality)
	bad := strings.Replace(eufy, "grid: {", "grid: {sourceQuality: low, ", 1)
	if _, err := config.Load(writeConfig(t, bad)); !errors.Is(err, rc.ErrInvalid) || !strings.Contains(err.Error(), "does not support quality") {
		t.Fatalf("unsupported native Eufy tier must fail explicitly: %v", err)
	}
}
