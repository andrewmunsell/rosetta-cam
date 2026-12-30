package config

import "testing"

func TestYAMLFrameRate(t *testing.T) {
	const base = "recorders:\n  yard:\n    onvif:\n      "
	for _, test := range []struct {
		input string
		want  int
	}{
		{"{}", 0}, {"{fps: auto}", 0}, {"{fps: 'auto'}", 0}, {"{fps: 15}", 15}, {"{fps: 50}", 50}, {"{fps: 60}", 60},
	} {
		var doc document
		data := base + "video: " + test.input + "\n      streams: {fps: " + test.input + "}"
		if err := decodeDocument([]byte(data), &doc); err != nil {
			t.Fatal(err)
		}
		cfg := doc.Recorders["yard"].ONVIF
		if cfg.Video.FPS != test.want || cfg.Streams["fps"].FPS != test.want {
			t.Fatalf("unexpected frame rates for %s: %+v", test.input, cfg)
		}
	}
	for _, settings := range []string{
		"video: {fps: 0}", "video: {fps: null}", "video: {fps: 2.5}", "video: {fps: '10'}",
		"video: {fps: auto, fps: 15}", "video: {fps: auto, typo: 1}",
		"streams: {one: {fps: 0}}", "streams: {one: {fps: fast}}",
		"streams: {one: {fps: auto, fps: auto}}", "streams: {one: {fps: auto, typo: 1}}",
	} {
		if err := decodeDocument([]byte(base+settings), &document{}); err == nil {
			t.Errorf("accepted %s", settings)
		}
	}
}

func TestFrameRateAlias(t *testing.T) {
	var doc document
	err := decodeDocument([]byte(`recorders:
  yard:
    onvif:
      streams:
        main: {fps: &rate auto}
        small: {fps: *rate}
      name: *rate
`), &doc)
	if err != nil {
		t.Fatal(err)
	}
	cfg := doc.Recorders["yard"].ONVIF
	if cfg.Name != "auto" || cfg.Streams["small"].FPS != 0 {
		t.Fatalf("changed an unrelated alias: %+v", cfg)
	}
}

func TestAutomaticDimensions(t *testing.T) {
	const base = "recorders:\n  yard:\n    onvif:\n      "
	for _, settings := range []string{
		"video: {width: auto, height: auto, fps: 25}",
		"streams: {width: {width: &size auto, height: *size}}",
		"streams: {height: {width: 3840, height: 2160, fps: auto}}",
	} {
		var doc document
		if err := decodeDocument([]byte(base+settings), &doc); err != nil {
			t.Errorf("%s: %v", settings, err)
		}
	}
	for _, settings := range []string{
		"video: {width: 0}", "video: {height: null}", "video: {height: '720'}",
		"video: {width: 1920, width: auto}", "video: {height: 2.5}",
		"streams: {detail: {width: auto, height: maximum}}",
		"streams: {detail: {height: auto, typo: 1}}",
	} {
		if err := decodeDocument([]byte(base+settings), &document{}); err == nil {
			t.Errorf("accepted %s", settings)
		}
	}
}
