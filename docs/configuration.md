# YAML configuration

Set `ROSETTA_CAM_CONFIG` to a YAML file path. For `run`, `simulate` and `validate`, an explicit `-config FILE` overrides the environment variable. This option also works when the host reserves `ROSETTA_` variables, as observed under Apple’s Rosetta emulation of Linux amd64. Rosetta Cam reads the file once at startup. Restart to apply changes. A relative path starts at the process working directory.

```sh
export ROSETTA_CAM_CONFIG="$PWD/examples/rosetta.yaml"
go run ./cmd/rosetta validate
go run ./cmd/rosetta run
```

The [example](../examples/rosetta.yaml) runs for five seconds. It exercises motion, passive attachment to a self-waking camera and an explicit simulated viewer. Expect two remote wakes for `yard` and one passive attachment for `gate`.

| Entry point | With a path | With the variable unset |
| --- | --- | --- |
| `validate` | Check the document, bindings, policy and schedule without starting adapters or writing files | Error |
| `pair eufy ACCOUNT` | Interactively sign in and map configured aliases to cameras | Error |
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

`cameras` is a map with at least one entry. Choose `type: sim` or `type: eufy` for each source. Both accept `group`, `showCameraName`, `activityIndicator`, `dynamicTiming` and `snapshotSchedule`. Place adapter-specific settings in the section matching `type`. The same convention applies to recorders. For example, a camera with `type: sim` can set `sim: {latency: 200ms}`. A camera with `type: eufy` uses an `eufy` section, as shown below.

Adapter options must be nested under the matching type. Rosetta rejects flat adapter fields and mismatched sections. A YAML `null` section is treated as omitted. An empty mapping (`{}`) is a supplied section and must match the type.

| Camera field | Default | Meaning |
| --- | --- | --- |
| `group` | Independent | Cameras in the same named group share one upstream slot. |
| `showCameraName` | `true` | Show the [camera name](#camera-name-on-status-cards) on sleeping, waking and unavailable screens. |
| `activityIndicator` | `true` | Show [alternating blocks](#activity-indicator-per-camera) on every status card for this camera. |
| `dynamicTiming` | `auto` | [Frame rate policy](#dynamic-timing-per-camera) for all ONVIF profiles of this camera. Choose `auto`, `always` or `never`. |
| `snapshotSchedule` | `[]` (off) | [Cron expressions](#scheduled-background-refresh) for refreshing the blurred background. |
| `sim.selfWakeOnly` | false | When true, the camera requires an `available` event before video can start. Motion still raises an alarm. |
| `sim.codec` | jpeg | Choose `jpeg`, `h264` or `h265`. Compressed modes generate a ten-frame 720p loop on the first unstalled frame of each session. |
| `sim.latency` | 0s | Delay before generating the first simulated frame. |
| `sim.interval` | 100ms | Time between source frames. The proxy has its own output interval. |

A [Eufy camera](eufy.md) requires a reference in `eufy.account` from `adapters.eufy.accounts` and a local `eufy.device` alias unique within that account. Supply a two-letter uppercase `country`, `stateDir` and `encryptionKeyFile` for each account. Paths resolve relative to the YAML file. For unattended login, set [`credentialsFile`](account-files.md) to a read-only JSON file containing the email and password. Set `eufy.deviceId` on each camera to its serial number, or set [`devicesFile`](account-files.md#separate-device-mappings) on the account for a separate alias-to-ID map. The mapping source is independent of login. If you omit all three settings, pair and choose cameras interactively. Keep passwords and tokens out of YAML.

Every configured Eufy camera supports [motion video](eufy.md#motion-video) and authorized library demand. ONVIF clients remain passive. Simulator events cannot target a Eufy source.

Set [`followLiveView: true`](eufy.md#follow-eufy-live-view) to follow an external live view when the hub reports camera viewer counts. This is off by default.

`recorders` is an optional map. Each entry requires a type and a nonempty `cameras` list of distinct configured camera IDs.

- **sim** keeps the latest frame per camera. Set `sim.history` to retain more updates per camera. The CLI prints state changes. Scheduled viewer events require `allowDemand: true` and only work on mapped cameras. A recorder is passive by default.
- **onvif** exposes exactly one camera over HTTP and RTSP. The binding is always passive and rejects `allowDemand: true` and any other recorder section. See the [continuous example](../examples/protect.yaml).
- **capture** saves MJPEG and JSONL for its mapped cameras. Supply a unique `capture.directory`, either absolute or relative to the YAML file. The recorder creates missing directories and refuses to overwrite existing recordings. It has no viewer permissions or in-memory history settings.

To capture the minimal example, add this entry inside `recorders`.

```yaml
  archive:
    type: capture
    cameras: [patio]
    capture:
      directory: clips
```

For an additional capture of **all** cameras, use `run -out NEW_DIRECTORY`. This flag uses the working directory for relative paths and reserves the recorder ID `cli-capture`. Both capture modes require a positive `simulation.duration` to bound disk use.

### Scheduled background refresh

Omit `snapshotSchedule` or use `[]` to leave it off. To refresh the blurred scene every half hour on weekdays from 07:00 through 18:30 and twice on weekends, add the schedule to the camera itself.

```yaml
cameras:
  backyard:
    type: eufy
    group: homebase
    snapshotSchedule:
      - "*/30 7-18 * * MON-FRI"
      - "0 10,16 * * SAT,SUN"
    eufy:
      account: home
      device: backyard
      followLiveView: false
```

Each quoted expression has five fields in order — minute, hour, day of month, month and day of week. Use the process [`TZ`](#sleeping-timestamp) for local time. Rules are combined. Overlapping matches trigger one wake. Rosetta waits for the next match after startup and skips missed runs. Validation requires a camera adapter that can wake remotely and capture a fresh picture, plus a mapped recorder that renders status backgrounds, such as the ONVIF device.

**Battery and privacy.** Each refresh briefly wakes the physical camera for one picture, even without an NVR reader. The adapter chooses the most direct supported method. [Eufy](eufy.md#scheduled-snapshots) currently requires a brief private video pull. The recorder keeps receiving the sleeping card. Only the blurred background changes in the sleeping and waking cards on all profiles, including their ONVIF JPEGs. The scene may still be recognizable and recorded. A refresh preserves the sleep time and never raises motion. Before the first real return to sleep the subtitle stays blank.

**Stream measurements.** Video pulls can also supply the [resolution](#resolution-per-stream). If the input still needs an [automatic frame rate](#frame-rate-per-stream), the private pull can continue briefly after the first picture. Once the rate is locked or all profiles for that input use numeric rates, the pull stops at the first usable picture. A native still request needs no video and leaves the rate unchanged.

Live demand takes priority. Rosetta skips unavailable or busy cameras. Scheduled cameras on one hub take turns within the matching minute. A genuine motion event or authorized view can interrupt a refresh and start a normal live session. A failed pull leaves the previous background in place. The deadline is the shorter of `policy.firstFrameTimeout` and `policy.maxLive`. The next attempt waits for the next matching minute.

### Camera name on status cards

Rosetta shows the ONVIF display name in the upper left of every sleeping, waking and unavailable card. Set `recorders.<id>.onvif.name` to choose the name. If you omit it, Rosetta uses the camera ID. The same name appears on all stream qualities and ONVIF snapshots. Live video stays unchanged.

To hide the name for one camera, set `showCameraName: false` and restart Rosetta. This leaves the ONVIF device name and activity indicator unchanged.

```yaml
cameras:
  yard: {type: sim, showCameraName: false}
```

The cards use uppercase lettering. Long names are shortened in the middle to keep camera numbers visible. If the name contains characters outside the built-in ASCII font, the card uses the camera ID. Very small thumbnails omit the name if there isn’t room.

### Activity indicator per camera

By default, two blocks in the upper-right corner alternate once per second on sleeping, waking and unavailable views. Set `activityIndicator: false` under a camera ID to hide both blocks on all its RTSP streams and ONVIF snapshots. Restart Rosetta to apply the change. Live footage, the sleeping timestamp and frame rates stay unchanged.

The [multi-camera example](../examples/multi-camera.yaml) keeps the default on Yard and hides the blocks on Gate.

```yaml
cameras:
  yard: {type: eufy, group: homebase, eufy: {account: home, device: back}}
  gate: {type: sim, activityIndicator: false}
```

### Dynamic timing per camera

Set `dynamicTiming` directly under a camera ID. It applies to all of that camera's ONVIF outputs. Restart Rosetta to apply the change.

```yaml
cameras:
  yard:
    type: eufy
    dynamicTiming: always
    eufy:
      account: home
      device: yard
  garage:
    type: sim
    dynamicTiming: auto
  gate:
    type: sim
    dynamicTiming: never
```

| Value | Behavior |
| --- | --- |
| `auto` or omitted | Only switch a profile when every connected reader of that profile [explicitly requests dynamic timing](media.md#automatic-frame-rate-selection). An ordinary reader restores the normal rate. |
| `always` | Use dynamic timing for all readers, including clients that make no request. Choose this after checking live view and recorded playback on every downstream recorder. [Our Protect test](compatibility-tests.md#variable-frame-rate) used this behavior. |
| `never` | Keep the measured or manually selected frame rate through sleep, wake and live video, even when a reader requests dynamic timing. |

In dynamic mode, stable status cards run at **1 fps**. A change of picture can arrive sooner. Live video follows available frames up to the [rate selected for each stream](#frame-rate-per-stream). For example, a 15 fps camera can supply an automatic main profile and a preview capped at 5 fps. Encoder metadata that cannot safely support variable timing keeps the regular rate.

### ONVIF devices

Each `type: onvif` recorder has an `onvif` map. Use one binding per virtual camera, with all bindings in the same YAML file and container. Configure the address that the NVR can reach explicitly. The proxy uses that address in service, snapshot, subscription and stream URLs.

| Field under `onvif` | Default | Meaning |
| --- | --- | --- |
| `advertisedHost` | Required | IPv4 address or ASCII DNS name the recorder can resolve and reach. With Docker port publishing, use the host’s LAN address or name. |
| `listenHost` | `127.0.0.1` | Local IPv4 address. Set `0.0.0.0` inside a container with published ports. |
| `onvifPort`, `rtspPort` | 8080, 8554 | Two distinct TCP listeners. |
| `advertisedOnvifPort`, `advertisedRtspPort` | Listener ports | Override to match the externally published ports when using NAT. |
| `username` | Required | A valid ID used for both ONVIF and RTSP. |
| `passwordFile` | Required | Absolute or relative to the YAML directory. Supply a separate secret file with one password, 12–256 printable ASCII characters without whitespace. A trailing newline is allowed. |
| `name` | Camera ID | Display name, up to 96 bytes. |
| `identity` | Camera ID | Stable unique ID used for the serial number, UUID and virtual MAC address. Preserve across restarts. |
| `discoveryInterface` | Disabled | Interface name visible to this process for IPv4 WS-Discovery probes on UDP 3702. Enable only where multicast reaches the NVR. |
| `video.width`, `video.height` | `auto` | [Learn the resolution](#resolution-per-stream) or set both dimensions. The same settings apply to each named stream. |
| `video.fps` | `auto` | [Measure once](#frame-rate-per-stream) or override with an integer from 1 to 60. Also applies to `streams.<id>.fps`. |
| `video.bitrateKbps` | 1500 | H.264 encoding target from 64 to 50000 kbps. |
| `streams` | One profile from `video` | Named profiles for this device. Use either `streams` or `video`. |
| `mainStream` | Required for multiple profiles | Name of the stream to publish first and serve at the original camera URL. |

Validation checks the settings and rejects duplicate identities and overlapping endpoints. Startup reads each secret, binds the ports and prepares the cached H.264 status images with `rosetta-media`. Rotate credentials by replacing the mounted file and restarting. The first video keyframe must be ready on every device before the scheduled events begin. If startup fails, the configured run exits with a recorder error.

During continuous operation, a recorder that fails after startup goes offline. Rosetta Cam logs its ID and keeps the other devices running. When a camera loses its last recorder, automatic pulls stop so another camera can use the shared hub. Restart to restore the failed device. If the last output fails, Rosetta Cam exits so the container manager can restart it. Timed simulations still stop on the first recorder error.

HTTP and RTSP are unencrypted. Restrict access to the recorder network. Use a dedicated password per camera. A snapshot, a profile lookup and an RTSP reader all leave the simulated camera asleep until the scenario triggers it.

### Resolution per stream

Omit both dimensions or set `width: auto` and `height: auto`. Rosetta starts with the adapter’s suggested size, or 1280×720 if none is available. It uses the largest picture by pixel count in the first measurement window. Later video scales to that size, even across separate wakes. Restart Rosetta to measure again.

For an automatic main stream and a fixed preview, use these fields under `onvif`. Set the bitrate for each output separately. A higher resolution does not raise the bitrate automatically.

```yaml
mainStream: detail
streams:
  detail: {width: auto, height: auto, fps: auto, bitrateKbps: 8000}
  preview: {width: 640, height: 360, fps: 5, bitrateKbps: 400}
```

For a single stream, use `video: {fps: auto, bitrateKbps: 8000}`. To override resolution alone, use a pair such as `video: {width: 1920, height: 1080, fps: auto}`. Use even dimensions of at least 16 pixels, up to 3840×2160 landscape or 2160×3840 portrait. Rosetta fits automatic sizes within these limits and pads the frame to preserve the scene’s aspect ratio.

Resolution and FPS share one sample. When all profiles for the input specify a numeric FPS, Rosetta takes the largest of the first 13 live pictures or the pictures available before the stream ends. A [private video refresh](#scheduled-background-refresh) with a fixed FPS uses just the first usable picture. A camera’s separate still-photo mode never sets the video resolution.

### Frame rate per stream

Omit `fps` or set `fps: auto` in `video` or in any named stream. Rosetta uses 10 fps provisionally and measures the first real video it receives, including a stream already running at startup. Motion, live view and a [scheduled snapshot](#scheduled-background-refresh) that requires video are equally eligible. Rosetta never wakes a camera just to measure it. A motion alert without video, a status card or a passive RTSP connection cannot set the rate.

Each input quality gets one [stable measurement](media.md#measuring-the-first-live-input). Automatic profiles sharing that input keep the same rate in memory until Rosetta exits. If a session ends too soon to measure, Rosetta waits for enough video in a later session. To relearn a rate after changing camera settings, restart Rosetta.

Automatic output tops out at 60 fps. The log shows the measured input rate (`measuredFPS`) and the rate used for automatic profiles (`autoFPS`). Higher rates need more encoder capacity.

Rosetta applies the measured size and frame rate together. **Only profiles whose output changes restart RTSP, once each.** Readers reconnect to the same URLs. This can cause a brief gap during live video or while the sleeping card is on screen. Set numeric values for width, height and FPS to skip calibration for a profile. Other profiles can still measure the same input.

Measurement works with all [dynamic timing policies](#dynamic-timing-per-camera), including `never` and an NVR that never requests variable timing. With fixed timing, the selected rate applies to both live video and status cards. With dynamic timing, it is the live ceiling.

### Stream qualities and main stream

To add a preview to a camera, replace the existing `video` block under `recorders.<id>.onvif` with the following fields. Both outputs use the same camera input. This works with the current Eufy adapter.

```yaml
mainStream: detail
streams:
  preview: {width: 640, height: 360, fps: 5, bitrateKbps: 400}
  detail: {width: 1280, height: 720, fps: auto, bitrateKbps: 1500}
```

For a camera named `yard`, ONVIF Media and Media2 return these profiles in order. Each profile has its own encoder settings and authenticated snapshot URL. The camera identity, motion events, credentials and ports are shared.

| YAML stream | ONVIF token | RTSP path |
| --- | --- | --- |
| `detail` | `main` | `/yard` |
| `preview` | `preview` | `/yard/preview` |

Any stream can be main, including a lower resolution. Changing `mainStream` switches what the original URL serves. The other profiles follow in alphabetical order. An NVR may choose its own profile or cache previous URLs. A single entry becomes main automatically. Use one or more distinct IDs of 1–64 ASCII letters, digits, underscores or hyphens, starting with a letter or digit. The name `main` is reserved for the primary stream.

Every profile automatically uses its own [blurred last frame](media.md#what-runs-while-the-camera-sleeps) for both sleeping and waking backgrounds. No YAML change is required. After a restart the background stays blue until a live session or scheduled refresh supplies a picture.

**Selecting camera inputs.** Set `sourceQuality` on a stream to request a quality the adapter can deliver concurrently. Omit it or use `default` for the ordinary input. Reusing an input across outputs requires only one copy from the camera. Unsupported quality IDs fail validation before starting the camera. The output fields use the same units and ranges as `video`.

```yaml
mainStream: detail
streams:
  detail: {sourceQuality: high, fps: auto}
  grid: {sourceQuality: medium, fps: 5}
  preview: {sourceQuality: low}
```

The [complete simulator example](../examples/streams.yaml) uses three distinct H.264 sources. Simulated H.264 and H.265 cameras offer `high` (1280×720, 1500 kbps), `medium` (640×360, 650 kbps) and `low` (320×180, 250 kbps) as output defaults at 10 fps. The JPEG simulator and [Eufy](eufy.md#stream-quality) offer only `default`. Rosetta Cam does not impose a fixed profile count. Each live output needs a transcode slot, even when several outputs share one input. Size `media.limits.maxConcurrentTranscodes` for the total number of profiles that should be live together.

## Sleeping timestamp

After live video ends, each profile shows a smaller line such as **SINCE 2026-12-29 19:03:02** under **CAMERA SLEEPING**. It marks the first time Rosetta observed the stream return to sleep. This can differ from when the physical camera powered down. The time stays fixed during playback. At startup the time is unknown, so the first blue card has no subtitle.

Set these environment variables on the Rosetta Cam process or container. They apply to all profiles and take effect on restart.

| Variable | Default | Meaning |
| --- | --- | --- |
| `TZ` | System local time, typically UTC in Docker | An IANA time zone such as `America/Los_Angeles`, `Europe/Berlin` or `UTC`. The images include time zone data. Daylight saving follows the selected zone at the sleep instant. |
| `ROSETTA_CAM_DATETIME_FORMAT` | `%Y-%m-%d %H:%M:%S` | A date or time format using the directives below. Rosetta adds `SINCE` automatically. |

For a 12-hour clock such as **SINCE 12/29/2026 07:03:02 PM PST**, add these flags before the image name in `docker run`.

```sh
-e TZ=America/Los_Angeles \
-e 'ROSETTA_CAM_DATETIME_FORMAT=%m/%d/%Y %I:%M:%S %p %Z' \
```

In Kubernetes, set the same names and values in the container's `env` list. For Intel image tests under Apple's amd64 emulation, use `RCAM_DATETIME_FORMAT` with `-config FILE` because the emulator reserves `ROSETTA_` variables. A nonempty `ROSETTA_CAM_DATETIME_FORMAT` takes precedence over the shorter alias.

The display supports these `strftime` directives.

| Directives | Meaning |
| --- | --- |
| `%Y`, `%y`, `%m`, `%d`, `%e` | Four- or two-digit year, month, day, space-padded day |
| `%a`, `%A`, `%b`, `%B` | Short and full weekday and month names in English |
| `%H`, `%I`, `%M`, `%S`, `%p` | 24- or 12-hour clock, minutes, seconds, AM or PM |
| `%F`, `%T`, `%R`, `%r` | Shortcuts for `%Y-%m-%d`, `%H:%M:%S`, `%H:%M`, `%I:%M:%S %p` |
| `%Z`, `%z`, `%%` | Zone abbreviation, numeric UTC offset, literal percent |

Use at most 96 bytes of ASCII with at least one date or time directive. The display uses uppercase lettering. Long captions can wrap at spaces. If a caption cannot fit in two lines on a small profile, Rosetta omits it. Run `rosetta validate` with your ONVIF configuration to catch unknown zones, directives and unsupported characters.

## Media settings

The optional top-level `media` map applies to all ONVIF devices. Individual output settings remain under each recorder's `onvif.video` or `onvif.streams`. See the [two-camera example](../examples/encoded.yaml) and [Intel Docker instructions](media.md#intel-preview).

```yaml
media:
  acceleration:
    backend: intel
    device: /dev/dri/renderD128
    fallback: disabled
  limits:
    maxConcurrentTranscodes: 4
```

| Field | Default | Meaning |
| --- | --- | --- |
| `acceleration.backend` | `software` | `software` uses libx264. `intel` requires the iHD driver. `auto` tries Intel when the render node is present. |
| `acceleration.device` | `/dev/dri/renderD128` | Render node inside the container. Only paths of the form `/dev/dri/renderD` followed by one to four digits are accepted. |
| `acceleration.fallback` | `software` for `auto`, otherwise `disabled` | `software` allows CPU recovery. `disabled` requires the requested backend, including Intel for `auto`. |
| `limits.maxConcurrentTranscodes` | 0 | Limit simultaneous live output workers to 1–1024. Zero removes the limit. Status images play while waiting for a slot. |

Validation checks syntax without accessing hardware. Startup logs the selected backend. A strict Intel configuration fails startup when it cannot encode a status image. If an individual live input fails, the output can continue on the unavailable card. Enabling software fallback allows recovery on CPU. The camera's own motion policy and upstream session limits apply independently.

## Global policy

Set these keys in the top-level `policy` map. Omitted or zero durations select the core defaults. Negative values are rejected.

| Field | Default | Purpose |
| --- | --- | --- |
| `interval` | 100ms | Policy and MJPEG capture clock, 1ms through 1s. ONVIF receives live pictures as they arrive and sends them at the selected profile rate. |
| `motionHold` | 30s | Time to keep requesting video after the latest accepted motion detection for that camera. |
| `alarmTimeout` | 10s | Clear an alarm if no matching clear arrives. |
| `maxLive` | 2m | Hard limit on a wake session, including retries. |
| `cooldown` | 30s | Pause after reaching that limit. |
| `firstFrameTimeout` | 15s | Wait for the first decodable frame. |
| `stallTimeout` | 3s | Maximum gap between live frames. |
| `retryDelay` | 1s | Delay before retrying transient errors. |
| `eventMaxAge` | 30s | Tolerance for stale or future camera events. |

### Motion video duration

```yaml
policy:
  motionHold: 12s
  alarmTimeout: 10s
  maxLive: 2m
```

With this policy, detections received at seconds 0 and 8 keep the same motion stream open until second 20. Each distinct detection restarts the 12-second timer, even while the alarm is active. Duplicate deliveries with the same event ID do not extend it. Waiting for a hub slot, waking the camera and retrying a failed pull all use time in that window.

If the source ends the stream normally at second 15, the picture goes back to **Camera sleeping** then. A fresh detection can start another pull. Errors can trigger retries within the remaining window. The ONVIF alarm clears separately, at second 18 in this example unless the camera reports an earlier clear. The NVR controls its own recording boundaries and retention.

A camera that starts a stream independently can stay live past the motion deadline, even if motion arrives during the stream. For passive attachments, the adapter must explicitly identify a motion-triggered stream for the hold to apply. Authorized viewer requests also have their own expiry. The `maxLive` safety limit applies to all sources and never resets on motion.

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

Use a fresh session ID for each view within a camera and recorder pair. A simulated viewer event is an explicit test input. [Native NVR live-view wake remains unsupported](support-matrix.md).

### Repeating a camera scenario

For a repeating adoption scenario, set `simulation.repeatEvery` to a period such as `30s` and omit `duration`. The schedule repeats until shutdown. Each event must occur before the end of the period. Include both active and clear edges since camera state persists across cycles. Use camera events only. Viewer sessions have single-use IDs and belong in finite tests. The same capture limits apply to a repeating run.

## Containers

Mount the file read-only and set the environment variable to its **container path**. The offline example below disables networking. For ONVIF, publish the two TCP ports, mount the password file and use [the networked example](../examples/protect.yaml).

```sh
docker run --rm --read-only --network=none --cap-drop=ALL \
  -v "$PWD/examples/rosetta.yaml:/etc/rosetta.yaml:ro" \
  -e ROSETTA_CAM_CONFIG=/etc/rosetta.yaml \
  ghcr.io/andrewmunsell/rosetta-cam:latest
```

For recording, mount a separate writable output directory and use an absolute path there. In Kubernetes, mount a ConfigMap containing the YAML and point the same environment variable at its file. Use a Job for a finite simulation so it does not restart indefinitely.
