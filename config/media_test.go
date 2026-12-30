package config_test

import (
	"testing"

	"rosettacam/config"
)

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
