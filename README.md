# Rosetta Cam

**Virtual camera preview · Go 1.26+ · [MIT](LICENSE)**

Rosetta Cam keeps a virtual video feed running while a battery camera sleeps. A recorder sees a sleeping image, a waking image, then live frames. By default, two small blocks in the upper-right corner of each status image alternate once a second so you can spot a frozen feed. You can [disable the indicator per camera](docs/configuration.md#activity-indicator-per-camera). Motion alarms can arrive before video. A recorder can stay connected through a camera outage and recovery.

The Go proxy exposes authenticated ONVIF devices with continuous H.264 over RTSP/TCP, JPEG snapshots and PullPoint motion events. All cameras, recorders and media workers run in **one container**. The [native libav worker](docs/media.md) accepts JPEG, H.264 and H.265. Software transcoding is the default. The Intel VA-API image is available for hardware testing.

Each profile's [sleeping and waking views](docs/media.md#what-runs-while-the-camera-sleeps) share a blurred, dimmed image from its last live session. The sleeping view also shows the [local time it returned to sleep](docs/configuration.md#sleeping-timestamp). The first view after startup is blue with no timestamp. Optional [scheduled snapshots](docs/configuration.md#scheduled-background-refresh) refresh just the blurred scene without changing the sleep time or sending live footage. Rosetta keeps these cards in memory and replays them with no running encoder. **The scene can still be recognizable and the NVR can record it.**

Rosetta [measures each input's frame rate once](docs/configuration.md#frame-rate-per-stream) from the first video it receives. Motion, live view and scheduled snapshots that use video can all supply that measurement. A rate change from the initial 10 fps causes one RTSP reconnect. Set a numeric `fps` per stream to skip measurement. [Dynamic timing](docs/configuration.md#dynamic-timing-per-camera) can separately reduce static views to 1 fps. By default all readers on a profile must request it. [UniFi Protect](docs/protect.md#lower-the-frame-rate-while-asleep) handled live and recorded playback in our simulator test with the per-camera override.

The [Eufy adapter](docs/eufy.md) forwards motion notifications and opens a bounded live stream on motion for every configured camera. On a T8160 with HomeBase 3, [`followLiveView: true`](docs/eufy.md#follow-eufy-live-view) can also mirror an external Eufy live view. **Opening an NVR app does not wake the camera.** The optional Eufy worker starts only for configured cameras. See the [support matrix](docs/support-matrix.md) and [multiple cameras per IP](docs/protect.md#more-cameras-in-the-same-container).

For account setup, choose [interactive pairing](docs/eufy.md#pair-in-docker) or a [mounted credentials file](docs/account-files.md) for unattended Docker, Compose and Kubernetes deployments. Specify each camera’s `eufy.deviceId` in YAML or use a [separate mapping file](docs/account-files.md#separate-device-mappings). Eufy may still require interactive verification.

Configure [`streams` and `mainStream`](docs/configuration.md#stream-qualities-and-main-stream) for multiple ONVIF profiles on one device. The [simulator example](examples/streams.yaml) selects three distinct source qualities. [Eufy](docs/eufy.md#stream-quality) currently supplies one input that can feed several output sizes.

## Try a virtual camera

Follow the [UniFi Protect trial guide](docs/protect.md) to build the image, mount a password file and adopt the [sample camera](examples/protect.yaml) by IP. The sample repeats a 30-second scenario with motion, live video, outage and recovery. [Protect 7.4.119](docs/protect.md#verified-motion-events) accepted the simulator and displayed basic motion events. Use a trusted LAN because HTTP and RTSP are unencrypted.

To try H.264 and H.265 together, follow the [two-camera Docker example](docs/media.md#try-two-cameras-in-one-container). The [encoded source test](virtualcam/encoded_test.go) decodes both codecs through the same RTSP connection, including a resolution change, an authenticated JPEG snapshot and recovery from an outage.

## Run the offline self-check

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

The [container workflow](docs/delivery.md#container-publishing) publishes to `ghcr.io/andrewmunsell/rosetta-cam`. The CPU image covers Linux AMD64 and ARM64. The [Intel image](docs/media.md#intel-preview) covers Linux AMD64 and requires a render device and YAML settings to use VA-API.

```sh
docker pull ghcr.io/andrewmunsell/rosetta-cam:latest
docker pull ghcr.io/andrewmunsell/rosetta-cam:intel-latest
```

Choose one image. For versioned releases, the CPU tag is the version number and the Intel tag adds an `intel-` prefix. To build and run the offline simulator locally, use the following commands.

```sh
docker build -t rosetta-cam:sim-local .
docker run --rm --read-only --network=none --cap-drop=ALL --security-opt=no-new-privileges rosetta-cam:sim-local
```

The build runs the default tests and verifies software encoding as a non-root user. The image includes FFmpeg, the native media worker, the Go binary, Node.js, the Eufy worker with production dependencies and license notices. The built-in demo needs no ports, secrets or devices and exits after the checks. To serve ONVIF and RTSP, use the [networked Docker command](docs/protect.md#start-one-container).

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
- A `CameraAdapter` exposes cached capabilities, an event feed and a cancellable stream. It emits immutable 480×270 JPEGs or [complete Annex B video packets](docs/media.md#source-contract). `AttachOnly` must never issue a wake. An adapter that supports [scheduled refreshes](docs/configuration.md#scheduled-background-refresh) implements `SnapshotCameraAdapter.CaptureSnapshot` to return one fresh picture.
- A `RecorderAdapter` receives a scoped port. `Next` and `Snapshot` are passive. Only explicitly authorized recorders can start, renew or end viewing sessions. Local callers can use `Wake` and `Release`. A successful request means accepted demand. Observe the state to confirm delivery. Only a recorder implementing [`BackgroundRenderer`](adapter.go) receives a private picture for status artwork.
- [`virtualcam.New`](virtualcam/config.go) builds a passive recorder for a single camera. Supply its mounted secret path and advertised IPv4 address. Wait for `Ready()` with a timeout and check the proxy's shutdown error if startup fails. The core uses [robfig/cron](https://github.com/robfig/cron) to calculate schedule times. The optional network adapter uses [gortsplib](https://github.com/bluenviron/gortsplib) and the config package uses [go-yaml](https://github.com/yaml/go-yaml).
- [Policy](config.go) sets motion hold, alarm timeout, live limit, cooldown, retry and stall deadlines. A camera shares a single pull across viewers. A named group models a hub with one slot. Motion can preempt a viewer and waiting demand expires normally.
- [Simulators](testkit/sim) expose motion, stream availability, offline, stall and drop controls, counters and bounded observation history. [Capture](testkit/capture) records until shutdown. Use it with bounded runs.

## Verify changes

```sh
make test
make soak
make load
```

See [build requirements](docs/media.md#development-and-verification). `make test` runs native tests, Go vet and race tests including ONVIF and RTSP on loopback. `make soak` checks two readers through 100 cycles. `make load` measures up to 16 concurrent pipelines. Plain `go test ./...` skips tests with missing external prerequisites.

## Production design

[Proposal](docs/proposal.md) · [Architecture and security](docs/architecture.md) · [Deployment and releases](docs/delivery.md) · [NVR × camera support](docs/support-matrix.md)

The production design adds more adapters, Intel hardware qualification and signed releases. These documents include planned interfaces beyond the current virtual cameras.
