# YAML configuration

Set `ROSETTA_CAM_CONFIG` to a YAML file path. Rosetta Cam reads it once at startup. Restart to apply changes. A relative path starts at the process working directory.

```sh
export ROSETTA_CAM_CONFIG="$PWD/examples/rosetta.yaml"
go run ./cmd/rosetta validate
go run ./cmd/rosetta run
```

The [example](../examples/rosetta.yaml) runs for five seconds. It exercises motion, passive attachment to a self-waking camera and an explicit simulated viewer. Expect two remote wakes for `yard` and one passive attachment for `gate`.

| Entry point | With a path | With the variable unset |
| --- | --- | --- |
| `validate` | Check the document, bindings, policy and schedule without starting adapters or writing files | Error |
| `run` or no arguments | Start the configured system | Error |
| `simulate` or default Docker command | Start the configured system | Built-in self-check |

An empty variable, unreadable file or invalid document fails startup. To return to the built-in demo, use `unset ROSETTA_CAM_CONFIG`. Validation does not probe output permissions or predict runtime availability.

## Minimal example

```yaml
apiVersion: rosettacam/v1
cameras:
  patio:
    type: sim
recorders:
  monitor:
    type: sim
    cameras: [patio]
simulation:
  duration: 3s
  events:
    - {at: 500ms, camera: patio, action: motion, active: true}
```

Use one YAML document up to 1 MiB with `apiVersion: rosettacam/v1`. Unknown fields, duplicate keys and unsupported adapter types fail validation. IDs for cameras, recorders, groups and sessions start with an ASCII letter or digit, followed by letters, digits, hyphens or underscores, up to 64 characters total. Use `true` and `false` for booleans and Go duration strings such as `150ms`, `3s` and `1m30s` for times.

## Adapter settings

`cameras` is a map with at least one entry. Each camera requires `type: sim` in the current release.

| Camera field | Default | Meaning |
| --- | --- | --- |
| `group` | Independent | Cameras in the same named group share one upstream slot. |
| `selfWakeOnly` | false | When true, the camera requires an `available` event before video can start. Motion still raises an alarm. |
| `latency` | 0s | Time to the first simulated frame. |
| `interval` | 100ms | Time between source frames. The proxy has its own output interval. |

`recorders` is an optional map. Each entry requires a type and a nonempty `cameras` list of distinct configured camera IDs.

- **sim** keeps the latest frame per camera. Set `history` to retain more updates per camera. The CLI prints state changes. Viewer commands require `allowDemand: true` and only work on mapped cameras. A recorder is passive by default.
- **capture** saves MJPEG and JSONL for its mapped cameras. Supply a unique `directory`, either absolute or relative to the YAML file. The recorder creates missing directories and refuses to overwrite existing recordings. It has no viewer permissions or in-memory history settings.

For example, add this entry inside `recorders` in the minimal example.

```yaml
  archive:
    type: capture
    cameras: [patio]
    directory: clips
```

For an additional capture of **all** cameras, use `run -out NEW_DIRECTORY`. This flag uses the working directory for relative paths and reserves the recorder ID `cli-capture`. Both capture modes require a positive `simulation.duration` to bound disk use.

## Global policy

Set these keys in the top-level `policy` map. Omitted or zero durations select the core defaults. Negative values are rejected.

| Field | Default | Purpose |
| --- | --- | --- |
| `interval` | 100ms | Output clock, 1ms through 1s. State changes also emit updates immediately. |
| `motionHold` | 30s | Video demand after a motion event. |
| `alarmTimeout` | 10s | Clear an alarm if no matching clear arrives. |
| `maxLive` | 2m | Hard limit on a wake session, including retries. |
| `cooldown` | 30s | Pause after reaching that limit. |
| `firstFrameTimeout` | 15s | Wait for the first decodable frame. |
| `stallTimeout` | 3s | Maximum gap between live frames. |
| `retryDelay` | 1s | Delay before retrying transient errors. |
| `eventMaxAge` | 30s | Tolerance for stale or future camera events. |

## Optional simulation schedule

With no `simulation.duration` or a duration of `0s`, Rosetta Cam stays up until interrupted. With no events, cameras start asleep and stay asleep. Each entry under `simulation.events` needs a `camera` and `action`. Supply `at` as an offset from simulator readiness, defaulting to zero. List events in nondecreasing order, before the end of a bounded run. Leave time for camera latency and frame delivery.

| Action | Additional fields | Effect |
| --- | --- | --- |
| `motion` | `active` | Set or clear motion. Video hold is independent of alarm clear. |
| `available` | `active` | Announce or withdraw a camera-initiated stream. |
| `offline` | `active` | Disconnect or restore a camera. |
| `stall` | `active` | Pause or resume frame delivery. |
| `drop` | None | Interrupt the current pull. |
| `start`, `renew` | `recorder`, `session`, `ttl` | Request a timed view or extend it. Use a positive TTL no longer than `maxLive`. |
| `end` | `recorder`, `session` | Release that view. |

Use a fresh session ID for each view within a camera and recorder pair. A simulated viewer command is an explicit test input. [Native NVR live-view wake remains unsupported](support-matrix.md).

## Containers

Mount the file read-only and set the environment variable to its **container path**.

```sh
docker build -t rosetta-cam:sim-local .
docker run --rm --read-only --network=none --cap-drop=ALL \
  -v "$PWD/examples/rosetta.yaml:/etc/rosetta.yaml:ro" \
  -e ROSETTA_CAM_CONFIG=/etc/rosetta.yaml \
  rosetta-cam:sim-local
```

For recording, mount a separate writable output directory and use an absolute path there. In Kubernetes, mount a ConfigMap containing the YAML and point the same environment variable at its file. Use a Job for a finite simulation so it does not restart indefinitely.

### Repeating a camera scenario

For adoption and soak tests, set `simulation.repeatEvery` to a period such as `30s` and omit `duration`. The schedule repeats until shutdown. Each event must occur before the end of the period. Include both active and clear edges since camera state persists across cycles. Use camera events only. Viewer sessions have single-use IDs and belong in finite tests. The same capture limits apply to a repeating run.
