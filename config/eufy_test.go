package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/config"
)

const withEufy = `apiVersion: rosettacam/v1
adapters:
  eufy:
    accounts:
      home: {country: US, stateDir: data/home, encryptionKeyFile: secrets/key}
cameras:
  garden: {type: eufy, account: home, device: yard, group: hub}
  front: {type: eufy, account: home, device: gate}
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
	a := p.Eufy["home"]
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

func TestEufyErrors(t *testing.T) {
	for _, change := range [][2]string{
		{"device: gate", "device: yard"}, {"device: yard", "device: bad/alias"},
		{"account: home", "account: house"}, {"country: US", "country: usa"},
		{"country: US", "country: US, password: password"}, {"stateDir: data/home", "stateDir: ''"},
		{"secrets/key", "data/home/key"}, {"secrets/key", "./data/other/../home/key"},
		{"type: sim", "type: sim, account: home"}, {"device: gate", "device: gate, interval: 1s"},
		{"device: yard", "device: yard, wakeOnMotion: true"},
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
