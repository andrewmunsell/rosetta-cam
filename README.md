# Rosetta Cam

**Hardware-free simulator MVP · Go 1.25+ · [MIT](LICENSE)**

Rosetta Cam keeps a virtual video feed running while a battery camera sleeps. A recorder sees a static sleeping image, a waking image, then live frames. Motion alarms can arrive before video. A recorder can stay connected through a camera outage and recovery.

This milestone includes the Go proxy, both adapter interfaces, simulated cameras and recorders, and a recording CLI. It runs offline. The core uses the Go standard library. The CLI configuration package uses [go-yaml](https://github.com/yaml/go-yaml). It has **no ONVIF or RTSP listener, Eufy integration or real NVR live-view trigger yet**. The [support matrix](docs/support-matrix.md) separates simulator behavior from hardware compatibility.

## Try it

With `ROSETTA_CAM_CONFIG` unset, run the built-in self-check from this checkout.

```sh
go run ./cmd/rosetta simulate
```

The scenario takes about six seconds. It prints transitions and exits nonzero if an expectation fails. It uses the same public Go interfaces as an embedding application.

| Camera | What the scenario checks |
| --- | --- |
| Yard | Passive snapshots keep the camera asleep. Motion wakes it. A later simulated viewer starts a separate session that survives an offline interval. |
| Gate | Remote wake is rejected. The camera announces its own stream and the proxy attaches without sending a wake command. |

A successful run ends with `PASS  yard 3 remote wakes, gate 1 passive attachment and 0 remote wakes`. Yard's third wake restores the interrupted viewer session. Viewer messages are synthetic, with explicit permission in the scenario.

## Configure with YAML

Point `ROSETTA_CAM_CONFIG` at a [YAML file](examples/rosetta.yaml). The example runs two cameras and two recorder roles for five seconds.

```sh
export ROSETTA_CAM_CONFIG="$PWD/examples/rosetta.yaml"
go run ./cmd/rosetta validate
go run ./cmd/rosetta run
```

When the variable is set, `simulate` also uses the file. To restore the built-in demo, run `unset ROSETTA_CAM_CONFIG`. See the [configuration guide](docs/configuration.md) for the policy, event schedule, recorder permissions and Docker mount.

## Run in one container

```sh
docker build -t rosetta-cam:sim-local .
docker run --rm --read-only --network=none --cap-drop=ALL --security-opt=no-new-privileges rosetta-cam:sim-local
```

The build stage runs the test suite. The final image contains the non-root CLI and license. Both simulated cameras and both recorder roles run in that single process. It needs no ports, secrets or devices and exits after the checks.

## Inspect the video

Pass a **new** output directory to add a third, passive recorder. Each camera gets a raw MJPEG file and a JSONL timeline. The CLI refuses to overwrite an existing directory.

```sh
go run ./cmd/rosetta simulate -out my-run
head -1 my-run/yard.jsonl
```

For Docker, mount a writable parent directory and pass `simulate -out /data/my-run` after the image name. The image defaults to UID 10001. On Linux, `--user "$(id -u):$(id -g)"` can match a host-owned bind mount.

Each timeline entry includes the camera ID, timestamp, state, motion flag, optional fault, sequence number, byte offset and JPEG size. To view at an approximate fixed rate with optional FFmpeg tools, run `ffplay -f mjpeg -framerate 10 my-run/yard.mjpeg`. The source clock emits ten frames per second by default plus immediate state changes. Use timeline timestamps for exact timing.

## Embed the proxy

Start with the [runnable example](example_test.go) and [adapter contracts](adapter.go). The local module path is `rosettacam` pending selection of the public repository. A separate local Go project can use a `replace` directive pointing to this checkout.

- `Open(ctx, Config)` validates the camera map and each recorder's explicit camera allowlist. It starts passive event watchers and provides a sleeping snapshot immediately. Call `Close()` to release streams, wait for adapters and collect recorder errors.
- A `CameraAdapter` exposes cached capabilities, an event feed and a cancellable stream. It emits complete immutable 480×270 JPEGs. `AttachOnly` must never issue a wake. The proxy checks incoming dimensions and decoding before showing live video.
- A `RecorderAdapter` receives a scoped port. `Next` and `Snapshot` are passive. Only explicitly authorized recorders can start, renew or end viewing sessions. Local callers can use `Wake` and `Release`. A successful request means accepted demand. Observe the state to confirm delivery.
- [Policy](config.go) sets motion hold, alarm timeout, live limit, cooldown, retry and stall deadlines. A camera shares a single pull across viewers. A named group models a hub with one slot. Motion can preempt a viewer and waiting demand expires normally.
- [Simulators](testkit/sim) expose motion, stream availability, offline, stall and drop controls, counters and bounded observation history. [Capture](testkit/capture) records until shutdown. Use it with bounded runs.

## Verify changes

```sh
go test -race ./...
go vet ./...
```

Tests use Go's virtual clock to exercise long timeouts without real sleeps. They cover alarm and video independence, mapping permissions, simultaneous viewers, replay, stale events, hub arbitration, frame corruption, slow consumers, outages and shutdown.

## Production design

[Proposal](docs/proposal.md) · [Architecture and security](docs/architecture.md) · [Deployment and releases](docs/delivery.md) · [NVR × camera support](docs/support-matrix.md)

The production design adds ONVIF/RTSP, encoded media, isolated worker lifecycles and optional vendor adapters, keeping one container per installation. These documents describe planned interfaces beyond this simulator.
