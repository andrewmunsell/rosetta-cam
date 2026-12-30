package config_test

import (
	"errors"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/config"
)

const nested = `apiVersion: rosettacam/v1
adapters:
  eufy:
    accounts:
      home: {country: US, stateDir: data/home, encryptionKeyFile: secrets/key}
cameras:
  garden:
    type: eufy
    group: hub
    eufy: {account: home, device: yard, liveVideo: true, followLiveView: true}
  gate: {type: sim, sim: {selfWakeOnly: true}}
recorders:
  monitor: {type: sim, cameras: [garden, gate], sim: {history: 8}}
  archive: {type: capture, cameras: [gate], capture: {directory: recordings}}
simulation: {duration: 1s}
`

func TestTypedAdapterSections(t *testing.T) {
	t.Setenv("PATH", "")
	plan, err := config.Load(writeConfig(t, nested))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Pairers["eufy"]["home"] == nil || plan.Pairers["other"]["home"] != nil ||
		plan.Pairers["eufy"]["other"] != nil {
		t.Fatal("pairing must be scoped to a specific platform and account")
	}
	cameras := plan.Config.Cameras
	if !cameras["garden"].Adapter.Capabilities().RemoteWake || cameras["gate"].Adapter.Capabilities().RemoteWake ||
		cameras["garden"].Group != "hub" {
		t.Fatal("misapplied adapter settings")
	}
	if _, ok := plan.Config.Recorders["archive"].Adapter.(config.CaptureDir); !ok {
		t.Fatal("capture not bound")
	}
}

func TestAdapterSectionErrors(t *testing.T) {
	for _, edit := range [][2]string{
		{"group: hub", "group: hub\n    sim: {latency: 0s}"},
		{"group: hub", "group: hub\n    liveVideo: false"},
		{"group: hub", "group: hub\n    selfWakeOnly: false"},
		{"group: hub", "group: hub\n    eufy: {}"},
		{"device: yard", "device: yard, typo: false"},
		{"account: home", "account: home, account: other"},
		{"selfWakeOnly: true", "account: home"},
		{"sim: {selfWakeOnly: true}", "eufy: {}"},
		{"sim: {selfWakeOnly: true}", "latency: 0s, sim: {}"},
		{"sim: {selfWakeOnly: true}", "latency: 0s, latency: 0s"},
		{"sim: {history: 8}", "sim: {history: 8}, capture: {}"},
		{"sim: {history: 8}", "sim: {history: 8}, history: 0"},
		{"capture: {directory: recordings}", "capture: {directory: recordings}, sim: {history: 0}"},
		{"capture: {directory: recordings}", "capture: {directory: recordings}, history: 0"},
		{"apiVersion:", "eufy: {}\napiVersion:"},
	} {
		doc := strings.Replace(nested, edit[0], edit[1], 1)
		if _, err := config.Load(writeConfig(t, doc)); !errors.Is(err, rc.ErrInvalid) {
			t.Errorf("expected invalid branch for %q, got %v", edit[1], err)
		}
	}
}

func TestOversizedAccountRejectedBeforeStartup(t *testing.T) {
	serial := strings.Repeat("x", 64<<10)
	doc := strings.Replace(nested, "device: yard", "device: yard, deviceId: "+serial, 1)
	_, err := config.Load(writeConfig(t, doc))
	if !errors.Is(err, rc.ErrInvalid) || !strings.Contains(err.Error(), "64 KiB") || strings.Contains(err.Error(), serial) {
		t.Fatal("oversized worker metadata must be rejected without logging the device ID")
	}
}

func TestLegacyMergedAdapterSettings(t *testing.T) {
	doc := `apiVersion: rosettacam/v1
adapters:
  eufy:
    accounts:
      home: {country: US, stateDir: data/home, encryptionKeyFile: secrets/key}
cameras:
  yard: &template {type: eufy, account: home, device: yard, liveVideo: true}
  gate: {<<: *template, device: gate}
  porch: {<<: *template, account: home, device: porch}
  side: {<<: *template, device: side, liveVideo: false}
`
	plan, err := config.Load(writeConfig(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	for id, camera := range plan.Config.Cameras {
		if camera.Adapter.Capabilities().RemoteWake != (id != "side") {
			t.Fatalf("lost merged settings for %q", id)
		}
	}
}

func TestNullAdapterSectionIsOmitted(t *testing.T) {
	doc := `apiVersion: rosettacam/v1
cameras:
  yard: {type: sim, eufy: null}
recorders:
  monitor: {type: sim, cameras: [yard], capture: null}
`
	plan, err := config.Load(writeConfig(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Pairers) != 0 {
		t.Fatal("null section created account bindings")
	}
}
