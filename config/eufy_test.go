package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/adapters/camera/eufy"
	"rosettacam/config"
)

const withEufy = `apiVersion: rosettacam/v1
adapters:
  eufy:
    accounts:
      home: {country: US, stateDir: data/home, encryptionKeyFile: secrets/key}
cameras:
  garden: {type: eufy, group: hub, eufy: {account: home, device: yard}}
  front: {type: eufy, eufy: {account: home, device: gate}}
  side: {type: sim}
recorders:
  monitor: {type: sim, cameras: [garden, front, side]}
`

func TestPassiveEufyConfiguration(t *testing.T) {
	t.Setenv("PATH", "")
	path := writeConfig(t, withEufy)
	p, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Pairers["eufy"]["home"].(eufy.Account)
	if a.Country != "US" || len(a.Devices) != 2 || a.StateDir != filepath.Join(filepath.Dir(path), "data", "home") ||
		a.EncryptionKeyFile != filepath.Join(filepath.Dir(path), "secrets", "key") {
		t.Fatal("incorrect account configuration")
	}
	if _, err := os.Stat(a.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("validation touched storage")
	}
	if p.Config.Cameras["garden"].Group != "hub" || !p.Config.Cameras["side"].Adapter.Capabilities().RemoteWake {
		t.Fatal("mixed adapters bound incorrectly")
	}
	for _, id := range []string{"garden", "front"} {
		adapter := p.Config.Cameras[id].Adapter
		if adapter.Capabilities().RemoteWake {
			t.Fatal("unexpected wake")
		}
		for _, mode := range []rc.OpenMode{rc.AttachOnly, rc.AllowWake} {
			if err := adapter.Stream(t.Context(), mode, nil); !errors.Is(err, rc.ErrUnsupported) {
				t.Fatalf("stream mode %v: %v", mode, err)
			}
		}
	}
	if _, err := config.Load("../examples/eufy.yaml"); err != nil {
		t.Fatal(err)
	}
}

func TestEufyLiveVideoOptIn(t *testing.T) {
	t.Setenv("PATH", "")
	data := strings.Replace(withEufy, "device: yard", "device: yard, liveVideo: true", 1)
	data = strings.Replace(data, "device: gate", "device: gate, liveVideo: false", 1)
	p, err := config.Load(writeConfig(t, data))
	if err != nil {
		t.Fatal(err)
	}
	if live := p.Pairers["eufy"]["home"].(eufy.Account).LiveDevices; len(live) != 1 || live[0] != "yard" {
		t.Fatalf("unexpected streaming aliases: %v", live)
	}
	if len(p.Pairers["eufy"]["home"].(eufy.Account).FollowDevices) != 0 {
		t.Fatal("live video alone enabled external viewer detection")
	}
	// Neither validation nor pre-watch capability checks can start Node.
	for id, enabled := range map[string]bool{"garden": true, "front": false} {
		adapter := p.Config.Cameras[id].Adapter
		if adapter.Capabilities().RemoteWake != enabled {
			t.Errorf("incorrect wake capability for %s", id)
		}
		want := rc.ErrUnsupported
		if enabled {
			want = rc.ErrUnavailable
		}
		if err := adapter.Stream(t.Context(), rc.AllowWake, nil); !errors.Is(err, want) {
			t.Errorf("pre-watch stream %s: got %v, want %v", id, err, want)
		}
	}
	if p.Config.Recorders["monitor"].AllowDemand {
		t.Fatal("enabling live video granted a recorder wake permission")
	}
}

func TestEufyFollowLiveViewOptIn(t *testing.T) {
	t.Setenv("PATH", "")
	data := strings.Replace(withEufy, "device: yard", "device: yard, liveVideo: true, followLiveView: true", 1)
	data = strings.Replace(data, "device: gate", "device: gate, liveVideo: true, followLiveView: false", 1)
	p, err := config.Load(writeConfig(t, data))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Pairers["eufy"]["home"].(eufy.Account)
	if len(a.LiveDevices) != 2 || len(a.FollowDevices) != 1 || a.FollowDevices[0] != "yard" {
		t.Fatalf("unexpected live and follow aliases: %v %v", a.LiveDevices, a.FollowDevices)
	}
	if p.Config.Recorders["monitor"].AllowDemand {
		t.Fatal("following live view granted a recorder wake permission")
	}
}

func TestEufyErrors(t *testing.T) {
	for _, change := range [][2]string{
		{"device: gate", "device: yard"}, {"device: yard", "device: bad/alias"},
		{"account: home", "account: house"}, {"country: US", "country: usa"},
		{"country: US", "country: US, password: password"}, {"stateDir: data/home", "stateDir: ''"},
		{"secrets/key", "data/home/key"}, {"secrets/key", "./data/other/../home/key"},
		{"type: sim", "type: sim, account: home"}, {"device: gate", "device: gate, interval: 1s"},
		{"device: yard", "device: yard, wakeOnMotion: true"},
		{"type: sim", "type: sim, liveVideo: true"},
		{"type: sim", "type: sim, liveVideo: false"},
		{"type: sim", "type: sim, followLiveView: true"},
		{"type: sim", "type: sim, followLiveView: false"},
		{"device: yard", "device: yard, liveVideo: auto"},
		{"device: yard", "device: yard, followLiveView: true"},
		{"device: yard", "device: yard, liveVideo: false, followLiveView: true"},
		{"device: yard", "device: yard, liveVideo: true, followLiveView: auto"},
		{"device: yard", "device: yard, codec: h265"},
		{"cameras:\n", "      shared: {country: US, stateDir: data/home, encryptionKeyFile: second.key}\ncameras:\n"},
		{"cameras:\n", "      shared: {country: US, stateDir: data/other, encryptionKeyFile: secrets/key}\ncameras:\n"},
		{"recorders:\n", "simulation: {events: [{camera: garden, action: motion, active: true}]}\nrecorders:\n"},
	} {
		_, err := config.Load(writeConfig(t, strings.Replace(withEufy, change[0], change[1], 1)))
		if !errors.Is(err, rc.ErrInvalid) {
			t.Errorf("accepted %s: %v", change[1], err)
		}
	}
}

func TestAccountCredentialsPath(t *testing.T) {
	t.Setenv("PATH", "")
	const field = "country: US"
	with := func(path string) string {
		return strings.Replace(withEufy, field, field+", devicesFile: mappings/home.json, credentialsFile: "+path, 1)
	}
	path := writeConfig(t, with("secrets/./home.credentials.json"))
	plan, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Pairers["eufy"]["home"].(eufy.Account).DevicesFile != filepath.Join(filepath.Dir(path), "mappings/home.json") ||
		plan.Pairers["eufy"]["home"].(eufy.Account).CredentialsFile != filepath.Join(filepath.Dir(path), "secrets/home.credentials.json") {
		t.Fatal("credentialsFile did not resolve relative to the YAML")
	}
	for _, invalid := range []string{
		with("' '"), with("secrets/key"), with("mappings/home.json"), with("data/home/file"), with("data/home"),
		with("{email: test, password: test}"),
		strings.Replace(with("data/other/file"), "cameras:\n", "      other: {country: US, stateDir: data/other, encryptionKeyFile: other.key}\ncameras:\n", 1),
		strings.Replace(with("other.key"), "cameras:\n", "      other: {country: US, stateDir: data/other, encryptionKeyFile: other.key}\ncameras:\n", 1),
	} {
		if _, err := config.Load(writeConfig(t, invalid)); !errors.Is(err, rc.ErrInvalid) {
			t.Fatalf("expected invalid credential configuration, got %v", err)
		}
	}
}

func TestCameraMappingsIndependentFromCredentials(t *testing.T) {
	example, err := config.Load("../examples/file-login/rosetta.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if a := example.Pairers["eufy"]["home"].(eufy.Account); a.DeviceIDs["yard"] == "" || a.CredentialsFile == "" {
		t.Fatal("file login example must supply camera configuration and a separate login file")
	}
	account := strings.Replace(withEufy, "country: US", "country: US, credentialsFile: secrets/home.json", 1)
	one := strings.Replace(account, "device: yard", "device: yard, deviceId: CAMERA_ONE", 1)
	both := strings.Replace(one, "device: gate", "device: gate, deviceId: CAMERA_TWO", 1)
	for _, data := range []string{both, strings.Replace(both, ", credentialsFile: secrets/home.json", "", 1)} {
		plan, err := config.Load(writeConfig(t, data))
		if err != nil {
			t.Fatal(err)
		}
		a := plan.Pairers["eufy"]["home"].(eufy.Account)
		if a.DeviceIDs["yard"] != "CAMERA_ONE" || a.DeviceIDs["gate"] != "CAMERA_TWO" || a.DevicesFile != "" {
			t.Fatal("missing camera mapping")
		}
	}
	for _, data := range []string{
		account, one,
		strings.Replace(both, "CAMERA_TWO", "CAMERA_ONE", 1),
		strings.Replace(both, "CAMERA_TWO", "''", 1),
		strings.Replace(both, "type: sim", "type: sim, deviceId: CAMERA_THREE", 1),
		strings.Replace(both, "country: US", "country: US, devicesFile: cameras.json", 1),
		strings.Replace(account, "country: US", "country: US, devicesFile: data/home/mappings", 1),
	} {
		if _, err := config.Load(writeConfig(t, data)); !errors.Is(err, rc.ErrInvalid) || strings.Contains(err.Error(), "CAMERA_") {
			t.Fatalf("invalid or disclosed camera mapping: %v", err)
		}
	}
}
