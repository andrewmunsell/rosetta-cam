package rosettacam_test

import (
	"context"
	"fmt"
	"time"

	rc "rosettacam"
	"rosettacam/testkit/sim"
)

// The camera and the recorder have no direct reference to one another.
// Only the proxy can translate demand into a stream.
func ExampleOpen() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	yard := sim.NewCamera("yard", sim.CameraConfig{})
	recorder := sim.NewRecorder(10)
	updates := recorder.Observations()
	proxy, err := rc.Open(ctx, rc.Config{
		Cameras:   map[string]rc.Camera{"yard": {Adapter: yard}},
		Recorders: map[string]rc.Recorder{"passive": {Adapter: recorder, Cameras: []string{"yard"}}},
	})
	if err != nil {
		panic(err)
	}
	defer proxy.Close()

	// A passive recorder can observe video without permission to request it.
	for _, state := range []rc.State{rc.Sleeping, rc.Waking, rc.Live} {
		for {
			select {
			case <-ctx.Done():
				panic(ctx.Err())
			case u := <-updates:
				if u.State != state {
					continue
				}
				fmt.Println(u.Camera, u.State, u.Motion)
			}
			break
		}
		if state == rc.Sleeping {
			if err := yard.Motion(true); err != nil {
				panic(err)
			}
		}
	}
	// Output:
	// yard sleeping false
	// yard waking true
	// yard live true
}
