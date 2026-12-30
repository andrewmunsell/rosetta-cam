package eufy

import (
	"maps"
	"testing"

	rc "rosettacam"
)

func TestLiveDeviceAllowlist(t *testing.T) {
	a := Account{Devices: []string{"yard", "gate", "garage"}}
	for _, aliases := range [][]string{nil, {"unassigned"}} {
		a.LiveDevices = aliases
		init, caps := a.workerInit()
		if _, ok := init.Settings["liveDevices"]; ok || len(caps) != 0 {
			t.Fatal("event-only account requested media transport")
		}
	}
	a.LiveDevices = []string{"yard", "gate", "yard", "unassigned"}
	init, caps := a.workerInit()
	want := map[string]rc.Capabilities{"gate": {RemoteWake: true}, "yard": {RemoteWake: true}}
	if !maps.Equal(caps, want) || init.Settings["liveDevices"] != `["gate","yard"]` {
		t.Fatalf("inconsistent media permissions: %v, %q", caps, init.Settings["liveDevices"])
	}
}

func TestSnapshotDeviceAllowlist(t *testing.T) {
	a := Account{
		Devices:         []string{"events", "live", "both", "snapshot"},
		LiveDevices:     []string{"both", "live"},
		SnapshotDevices: []string{"both", "snapshot", "snapshot", "unassigned"},
		FollowDevices:   []string{"both", "snapshot", "events"},
	}
	init, caps := a.workerInit()
	want := map[string]rc.Capabilities{
		"both":     {RemoteWake: true, SnapshotWake: true},
		"live":     {RemoteWake: true},
		"snapshot": {SnapshotWake: true},
	}
	if !maps.Equal(caps, want) || init.Settings["liveDevices"] != `["both","live","snapshot"]` {
		t.Fatalf("inconsistent snapshot permissions: %v, %q", caps, init.Settings["liveDevices"])
	}
	if got := init.Settings["followDevices"]; got != `["both"]` {
		t.Fatalf("unexpected viewer permissions: %q", got)
	}
}

func TestFollowDeviceAllowlist(t *testing.T) {
	a := Account{Devices: []string{"yard", "gate", "garage"}, FollowDevices: []string{"yard"}}
	init, caps := a.workerInit()
	if _, ok := init.Settings["followDevices"]; ok || len(caps) != 0 {
		t.Fatal("following viewers enabled event-only video")
	}
	a.LiveDevices = []string{"yard", "gate", "unassigned"}
	for _, aliases := range [][]string{nil, {"garage", "unassigned"}} {
		a.FollowDevices = aliases
		init, _ := a.workerInit()
		if _, ok := init.Settings["followDevices"]; ok {
			t.Fatalf("unexpected followed aliases: %q", init.Settings["followDevices"])
		}
	}
	a.FollowDevices = []string{"yard", "unassigned", "garage", "gate", "yard"}
	init, _ = a.workerInit()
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
