package eufy

import (
	"maps"
	"testing"

	rc "rosettacam"
)

func TestAssignedCamerasSupportWake(t *testing.T) {
	a := Account{Devices: []string{"yard", "gate"}}
	_, caps := a.workerInit()
	want := map[string]rc.Capabilities{"gate": {RemoteWake: true}, "yard": {RemoteWake: true}}
	if !maps.Equal(caps, want) {
		t.Fatalf("unexpected capabilities: %v", caps)
	}
}

func TestFollowDeviceAllowlist(t *testing.T) {
	a := Account{Devices: []string{"yard", "gate", "garage"}}
	for _, aliases := range [][]string{nil, {"unassigned"}} {
		a.FollowDevices = aliases
		init, _ := a.workerInit()
		if _, ok := init.Settings["followDevices"]; ok {
			t.Fatalf("unexpected followed aliases: %q", init.Settings["followDevices"])
		}
	}
	a.FollowDevices = []string{"yard", "unassigned", "gate", "yard"}
	init, _ := a.workerInit()
	if got := init.Settings["followDevices"]; got != `["gate","yard"]` {
		t.Fatalf("unexpected followed aliases: %q", got)
	}
}

func TestCredentialsFileOptIn(t *testing.T) {
	a := Account{Name: "home"}
	init, _ := a.workerInit()
	if _, ok := init.Settings["credentialsFile"]; ok {
		t.Fatal("unexpected credential setting for interactive account")
	}
	a.CredentialsFile = "/run/secrets/camera.credentials.json"
	a.DevicesFile = "/config/cameras.json"
	init, _ = a.workerInit()
	if init.Settings["credentialsFile"] != a.CredentialsFile || init.Settings["devicesFile"] != a.DevicesFile {
		t.Fatal("missing worker file reference")
	}
	a.DevicesFile = ""
	a.DeviceIDs = map[string]string{"yard": "camera-id"}
	init, _ = a.workerInit()
	if init.Settings["deviceIds"] != `{"yard":"camera-id"}` || init.Settings["devicesFile"] != "" {
		t.Fatal("missing inline mapping")
	}
}
