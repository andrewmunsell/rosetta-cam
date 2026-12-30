package config_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	rc "rosettacam"
	"rosettacam/config"
)

func TestSnapshotSchedulePerCamera(t *testing.T) {
	t.Setenv("PATH", "") // validating a schedule must not contact the camera
	for _, key := range []string{"garden: {type: eufy", "side: {type: sim"} {
		id, _, _ := strings.Cut(key, ":")
		load := func(schedule string) (*config.Plan, error) {
			doc := strings.Replace(twoCameraDevices, key, key+", snapshotSchedule: "+schedule, 1)
			return config.Load(writeConfig(t, doc))
		}
		plan, err := load(`["*/30 7-18 * * MON-FRI", "0 10,16 * * SAT,SUN"]`)
		if err != nil {
			t.Fatal(err)
		}
		for name, c := range plan.Config.Cameras {
			var want []string
			if name == id {
				want = []string{"*/30 7-18 * * MON-FRI", "0 10,16 * * SAT,SUN"}
			}
			if !slices.Equal(c.SnapshotSchedule, want) {
				t.Fatalf("%s: got %v, want %v", name, c.SnapshotSchedule, want)
			}
		}
		if plan, err := load("[]"); err != nil || len(plan.Config.Cameras[id].SnapshotSchedule) != 0 {
			t.Fatalf("empty schedule must disable refresh: %v", err)
		}
		for _, invalid := range []string{`"0 * * * *"`, `["0 * * * *", "61 * * * *"]`, `["0 0 0 * * *"]`} {
			if _, err := load(invalid); !errors.Is(err, rc.ErrInvalid) {
				t.Errorf("accepted %s on %s: %v", invalid, id, err)
			}
		}
	}
	nested := strings.Replace(twoCameraDevices, "device: yard", `device: yard, snapshotSchedule: ["0 * * * *"]`, 1)
	if _, err := config.Load(writeConfig(t, nested)); !errors.Is(err, rc.ErrInvalid) {
		t.Fatalf("accepted schedule inside adapter settings: %v", err)
	}
}
