# Developing Rosetta Cam

[Project overview](../README.md) · [Configuration](configuration.md) · [Media pipeline](media.md) · [Container publishing](delivery.md#container-publishing)

Run these commands from the repository root. The Go examples need Go 1.26 or later. To serve ONVIF video locally, also [build the native media worker](media.md#development-and-verification).

## Run the offline self-check

To try the published image with Docker, run the following command.

```sh
docker run --rm --network=none ghcr.io/andrewmunsell/rosetta-cam:latest
```

To run the same check from source, clear any configured scenario first.

```sh
unset ROSETTA_CAM_CONFIG
go run ./cmd/rosetta simulate
```

The built-in scenario runs for about six seconds. It starts no network listeners and needs no camera credentials. A failed check returns a nonzero exit code.

| Camera | What the scenario checks |
| --- | --- |
| Yard | Snapshots leave the camera asleep. Motion wakes it once. A simulated viewer wakes it again and the proxy restores the session after an outage. |
| Gate | The camera rejects remote wake. When it starts streaming on its own, the proxy attaches to the stream. |

A successful run ends with `PASS  yard 3 remote wakes, gate 1 passive attachment and 0 remote wakes`. The viewer is a test input. [Opening an NVR app](support-matrix.md#recorder-compatibility) cannot send that request.

To test a local image build, run the same check in Docker.

```sh
docker build -t rosetta-cam:local .
docker run --rm --read-only --network=none --cap-drop=ALL --security-opt=no-new-privileges rosetta-cam:local
```

## Test a scenario

Set `ROSETTA_CAM_CONFIG` to a [YAML file](configuration.md) to run your own scenario. Both `run` and `simulate` use that file when the variable is set. The [two-camera example](../examples/rosetta.yaml) runs for five seconds.

```sh
export ROSETTA_CAM_CONFIG="$PWD/examples/rosetta.yaml"
go run ./cmd/rosetta validate
go run ./cmd/rosetta run
```

Use the [simulation schedule](configuration.md#optional-simulation-schedule) to reproduce motion, a stalled stream or an outage. To exercise the network services, try [two encoded cameras](media.md#try-two-cameras-in-one-container) or [a repeating scenario in Protect](protect.md#start-one-container).

### Inspect the output

For a finite run, pass a new directory to `-out`. The command refuses to overwrite an existing directory. The example below returns to the built-in scenario.

```sh
unset ROSETTA_CAM_CONFIG
go run ./cmd/rosetta simulate -out my-run
head -n 1 my-run/yard.jsonl
```

Each camera gets an MJPEG file and a JSON Lines timeline. Each entry records the camera, time, state, motion, fault if any, sequence number and the JPEG’s byte offset and size. To preview the recording with FFmpeg, run `ffplay -f mjpeg -framerate 10 my-run/yard.mjpeg`. Playback at 10 fps is approximate because state changes can add frames. Use the timeline for exact timing.

In Docker, mount a writable parent directory and pass `simulate -out /data/my-run` after the image name. The image runs as UID 10001 by default. On Linux, `--user "$(id -u):$(id -g)"` can match the owner of a bind mount.

## Embed the Go library

Run the [working example](../example_test.go) with `go test -run '^ExampleOpen$' .`. The module path is `rosettacam`. A separate Go project can use a local `replace` directive pointing to this checkout.

1. Bind camera and recorder adapters in [`Config`](../config.go). Give each recorder an explicit list of cameras. [Policy](configuration.md#global-policy) sets wake limits, motion hold and timeouts.
2. Call `Open(ctx, cfg)`. It validates the bindings, starts the event listeners and makes a sleeping snapshot available. Each camera shares one pull across its viewers. Cameras in the same group share one hub slot.
3. Observe updates to tell when video actually arrives. A successful `Wake` accepts a request. Use `Release` when the caller finishes viewing.
4. Call `Close()` to release streams, wait for adapters and collect recorder errors.

### Adapter contracts

- A [camera adapter](../adapter.go) reports cached capabilities, watches events and supplies a cancellable stream. Emit immutable 480×270 JPEGs or [complete H.264 or H.265 pictures](media.md#source-contract). In `AttachOnly` mode the camera must stay asleep until it starts streaming on its own.
- A camera that supports [scheduled snapshots](configuration.md#scheduled-background-refresh) implements `SnapshotCameraAdapter.CaptureSnapshot`. The adapter chooses the capture method. Only a recorder implementing `BackgroundRenderer` receives the private picture for the blurred background.
- A recorder reads updates and snapshots through its own port. Only recorders with explicit permission can request, renew or end a viewing session. See [input timing](media.md#measuring-the-first-live-input) for the optional frame rate and status preferences.
- [`virtualcam.New`](../virtualcam/config.go) creates a passive ONVIF device for one camera. Supply its password file and an advertised IPv4 address or DNS name reachable by the recorder. Wait for `Ready()` with a timeout and check the shutdown error if startup fails.

The [simulators](../testkit/sim) provide event controls, counters and a bounded history. The [capture recorder](../testkit/capture) writes frames until shutdown. Use it for bounded runs.

## Verify changes

Install the [build prerequisites](media.md#development-and-verification) first. Plain `go test ./...` can skip tests when external tools are missing.

| Command | Coverage |
| --- | --- |
| `make test` | Native media tests, Go vet and race tests, including ONVIF and RTSP on loopback |
| `make soak` | Two readers through 100 sleep and wake cycles |
| `make load` | Up to 16 concurrent media pipelines |

For adapter changes, run the [Eufy worker and integration tests](eufy.md#development-and-tests). For design context, see the [proposal](proposal.md), [architecture and security](architecture.md) and [delivery plan](delivery.md). These plans also describe work that hasn’t shipped.
