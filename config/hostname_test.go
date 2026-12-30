package config_test

import (
	"errors"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/config"
)

func TestAdvertisedDNSConflict(t *testing.T) {
	const doc = `apiVersion: rosettacam/v1
cameras: {yard: {type: sim}, gate: {type: sim}}
recorders:
  one:
    type: onvif
    cameras: [yard]
    onvif: {advertisedHost: Yard.Home.Arpa., username: test, passwordFile: yard.password}
  two:
    type: onvif
    cameras: [gate]
    onvif: {advertisedHost: gate.home.arpa, onvifPort: 8081, rtspPort: 8555, advertisedOnvifPort: 8554, username: test, passwordFile: gate.password}
`
	if _, err := config.Load(writeConfig(t, doc)); err != nil {
		t.Fatal(err)
	}
	conflict := strings.Replace(doc, "gate.home.arpa", "yard.home.arpa", 1)
	if _, err := config.Load(writeConfig(t, conflict)); !errors.Is(err, rc.ErrInvalid) {
		t.Fatalf("expected advertised endpoint conflict, got %v", err)
	}
}
