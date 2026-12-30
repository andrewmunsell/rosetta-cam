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
