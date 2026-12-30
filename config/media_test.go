package config_test

import (
	"strings"
	"testing"

	"rosettacam/config"
	"rosettacam/virtualcam"
)

func TestAutoFPSWithVideoIdentifiers(t *testing.T) {
	t.Setenv("PATH", "")
	const doc = `apiVersion: rosettacam/v1
cameras: {fps: {type: sim}}
recorders:
  video:
    type: onvif
    cameras: [fps]
    onvif:
      advertisedHost: 192.0.2.10
      username: test
      passwordFile: yard.password
      video: {fps: auto}
  streams:
    type: onvif
    cameras: [fps]
    onvif:
      advertisedHost: 192.0.2.11
      identity: other
      onvifPort: 8081
      rtspPort: 8555
      username: test
      passwordFile: yard.password
      mainStream: fps
      streams:
        fps: {fps: auto}
        preview: {fps: 5}
`
	if _, err := config.Load(writeConfig(t, doc)); err != nil {
		t.Fatal(err)
	}
}

const twoCameraDevices = withEufy + `  main:
    type: onvif
    cameras: [garden]
    onvif: {advertisedHost: 192.0.2.10, username: test, passwordFile: garden.password}
  other:
    type: onvif
    cameras: [side]
    onvif: {advertisedHost: 192.0.2.10, onvifPort: 8081, rtspPort: 8555, username: test, passwordFile: side.password}
`

func TestActivityIndicatorPerCamera(t *testing.T) {
	t.Setenv("PATH", "")
	for _, values := range [][2]string{{"", ""}, {"false", "true"}, {"true", "false"}} {
		doc := twoCameraDevices
		for i, key := range []string{"garden: {type: eufy", "side: {type: sim"} {
			if values[i] != "" {
				doc = strings.Replace(doc, key, key+", activityIndicator: "+values[i], 1)
			}
		}
		plan, err := config.Load(writeConfig(t, doc))
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"main", "other"} {
			device := plan.Config.Recorders[id].Adapter.(*virtualcam.Device)
			if got, want := device.ActivityIndicator(), values[i] != "false"; got != want {
				t.Errorf("%s activityIndicator %q: got %v, want %v", id, values[i], got, want)
			}
		}
	}
	for _, invalid := range []string{"side: {type: sim, activityIndicator: sometimes}", "side: {type: sim, activityIndicator: 1}"} {
		doc := strings.Replace(twoCameraDevices, "side: {type: sim}", invalid, 1)
		if _, err := config.Load(writeConfig(t, doc)); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestShowCameraName(t *testing.T) {
	t.Setenv("PATH", "")
	doc := strings.Replace(twoCameraDevices, "onvif: {", "onvif: {name: 'Yard & Garden', ", 1)
	for _, tc := range []struct{ option, want string }{
		{"", "Yard & Garden"},
		{", showCameraName: true", "Yard & Garden"},
		{", showCameraName: false", ""},
	} {
		input := strings.Replace(doc, "garden: {type: eufy", "garden: {type: eufy"+tc.option, 1)
		plan, err := config.Load(writeConfig(t, input))
		if err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{"main": tc.want, "other": "side"} {
			device := plan.Config.Recorders[id].Adapter.(*virtualcam.Device)
			if got := device.StatusCameraName(); got != want {
				t.Errorf("%s%s: camera name %q, want %q", id, tc.option, got, want)
			}
		}
	}
	bad := strings.Replace(doc, "side: {type: sim}", "side: {type: sim, showCameraName: sometimes}", 1)
	if _, err := config.Load(writeConfig(t, bad)); err == nil {
		t.Fatal("accepted a non-boolean camera name setting")
	}
}

func TestDynamicTimingPerCamera(t *testing.T) {
	t.Setenv("PATH", "")
	doc := twoCameraDevices
	for _, modes := range [][2]string{{"", ""}, {"auto", "always"}, {"always", "never"}, {"never", "auto"}} {
		input := doc
		for i, key := range []string{"garden: {type: eufy", "side: {type: sim"} {
			if modes[i] != "" {
				input = strings.Replace(input, key, key+", dynamicTiming: "+modes[i], 1)
			}
		}
		plan, err := config.Load(writeConfig(t, input))
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"main", "other"} {
			want := modes[i]
			if want == "" {
				want = "auto"
			}
			device := plan.Config.Recorders[id].Adapter.(*virtualcam.Device)
			if got := device.DynamicTiming(); string(got) != want {
				t.Fatalf("%s got %s, want %s", id, got, want)
			}
		}
	}
	for _, bad := range []string{"sometimes", "true", "1"} {
		input := strings.Replace(doc, "front: {type: eufy", "front: {type: eufy, dynamicTiming: "+bad, 1)
		if _, err := config.Load(writeConfig(t, input)); err == nil || !strings.Contains(err.Error(), "dynamicTiming") {
			t.Errorf("expected rejection even for unmapped ONVIF camera, got %v", err)
		}
	}
}

func TestMediaOptions(t *testing.T) {
	const base = `apiVersion: rosettacam/v1
cameras: {yard: {type: sim}}
recorders:
  device:
    type: onvif
    cameras: [yard]
    onvif: {advertisedHost: 192.0.2.10, username: test, passwordFile: test.password}
media: `
	for _, value := range []string{
		"{}",
		"{acceleration: {backend: auto}}",
		"{acceleration: {backend: intel, device: /dev/dri/renderD129, fallback: software}, limits: {maxConcurrentTranscodes: 2}}",
	} {
		if _, err := config.Load(writeConfig(t, base+value)); err != nil {
			t.Errorf("rejected %s: %v", value, err)
		}
	}
	for _, value := range []string{
		"{acceleration: {backend: fake}}",
		"{acceleration: {device: /dev/null}}",
		"{acceleration: {device: /dev/dri/renderD128/../../null}}",
		"{acceleration: {fallback: always}}",
		"{limits: {maxConcurrentTranscodes: -1}}",
		"{limits: {maxConcurrentTranscodes: 1025}}",
		"{limits: {maxTranscodes: 3}}",
	} {
		if _, err := config.Load(writeConfig(t, base+value)); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
}

func TestEncodedExample(t *testing.T) {
	t.Setenv("PATH", "")
	plan, err := config.Load("../examples/encoded.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Config.Cameras) != 2 || len(plan.Config.Recorders) != 3 {
		t.Fatal("missing simulator bindings")
	}
}
