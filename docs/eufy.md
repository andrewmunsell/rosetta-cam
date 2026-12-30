# Eufy motion and live video

[Configuration](configuration.md) · [Example](../examples/eufy.yaml) · [Recorder support](support-matrix.md)

Pair a Eufy Security account and expose each mapped camera as a separate ONVIF device in one container. Motion raises an ONVIF alarm and starts a bounded video pull for every configured camera.

For automated setup, use a [mounted credentials file](account-files.md) with Docker, Compose or Kubernetes. For a private terminal, follow [Pair in Docker](#pair-in-docker).

## Motion video

The camera mapping enables motion video. Cameras sharing a HomeBase should share a group.

```yaml
cameras:
  yard:
    type: eufy
    group: homebase
    eufy:
      account: home
      device: yard
```

A recognized push starts a bounded pull. Rosetta Cam shows **Waking camera** during startup and switches to the [live H.264 output](media.md) once the source can be decoded. It stops the SDK consumer and disconnects its station session at release. The sleeping image resumes on the existing connection.

- **Battery use.** Each distinct detection restarts [`policy.motionHold`](configuration.md#motion-video-duration) (default 30 seconds), including connection time. The session still ends by `maxLive`. The alarm clears separately after `alarmTimeout`. A longer hold increases battery use.
- **Power source.** For a camera confirmed to be on mains power, Rosetta Cam uses the wired streaming policy. Battery, solar and unknown power sources keep the SDK’s battery limit. SDK 0.8.0 sends a `battery-budget` trace notice after 45 seconds of video and stops 10 seconds later, even if motion continues. The camera or Rosetta Cam’s own timers can end a stream sooner.
- **Early stream end.** After video arrives, a station stop without an error or a peer close releases the motion hold. Rosetta Cam waits for fresh motion before waking the camera again. Eufy can also end a stream during a reconnect, so this signal alone cannot confirm physical sleep. Failed starts, timeouts and explicit SDK errors remain retryable within the hold.
- **Hub capacity.** Give cameras on the same HomeBase the same `group` to allow one pull at a time. A competing camera can run out of hold time while waiting. Concurrent live video on one HomeBase remains unverified.
- **App views.** Opening Protect, an RTSP reader or a snapshot URL stays passive. See below to follow a view opened from Eufy.
- **Failures.** A missing stream or lost connection can show **Unavailable**. Look for `stream_ended`, `first_frame_timeout`, `stalled` or `offline` in the monitor log. Consider `policy.retryDelay: 5s` to space retries during a hold.

## Camera startup

When push goes online, the adapter [prepares one unused SDK client per account](../adapters/camera/eufy/src/inventory.ts) in memory. It reads the cloud inventory without connecting to the station or waking cameras. After a pull takes that client, the adapter prepares its replacement in the background. A cold start, a failed refresh or simultaneous pulls can still require cloud discovery before video starts.

An unused inventory expires after ten minutes. The adapter discards incomplete results and invalidates prepared access on session rejection. Account permission changes can otherwise take up to ten minutes to appear. Station key lookup and connection happen on demand. For a confirmed HomeBase P2P route, the adapter starts video as soon as the SDK reports the station ready.

Set `ROSETTA_CAM_TRACE_PERFORMANCE=1` to log elapsed milliseconds since each pull reached the Eufy worker. Look for `perf adapter=eufy`, the temporary session number, `warm` or `cold`, `inventory-ready`, `live-request` and `first-packet`. The last stage marks a packet queued for the proxy, before validation or decoding. Other stages depend on the SDK and connection type. These diagnostics omit raw SDK messages and are off by default. See [media timing](media.md#first-picture-timing) for the output side.

## Scheduled snapshots

The optional [`snapshotSchedule`](configuration.md#scheduled-background-refresh) applies to the camera and works independently of `followLiveView`. SDK 0.8.0 exposes `snapshotStored()` for an existing push thumbnail and `snapshotLive()` for a still decoded from a live burst. Neither provides a verified fresh still without video. The Eufy adapter saves the first independently decodable picture from a private video pull. It stops immediately if the rate is known or fixed. When an automatic profile still needs a measurement, the adapter samples a few more frames within the same pull. Only the blurred scene reaches the NVR. The sleep time and motion state stay unchanged.

## Stream quality

The Eufy adapter supplies one live input per camera, called `default`. Use [named ONVIF streams](configuration.md#stream-qualities-and-main-stream) to produce several resolutions, frame rates or bitrates from that pull. All outputs share the camera's wake, motion hold and release. Selecting a larger output cannot add detail missing from the source.

With [automatic resolution](configuration.md#resolution-per-stream) and [`fps: auto`](configuration.md#frame-rate-per-stream), Rosetta keeps the largest picture size seen while measuring the initial frame rate. Later changes in the camera’s live quality are scaled to that output until Rosetta exits. The adapter uses camera timestamp differences when available. A notification alone cannot supply a measurement. A numeric override such as `fps: 5` can cap the preview while the main stream uses the measured rate.

The tested T8160 reports live quality choices including Auto, 4K, Low, Medium and High. SDK 0.8.0 exposes these as camera settings, with another setting for recording quality. Its live pull has no independent quality selector. Rosetta Cam leaves both settings alone and rejects requests for named native qualities such as `sourceQuality: low` on Eufy.

## Follow Eufy live view

Set `followLiveView: true` in the camera’s `eufy` section to follow a live view opened in the Eufy app. This is off by default. [We tested this feature](compatibility-tests.md#following-live-view-in-the-camera-app) with eufyCam 3 (T8160) paired with HomeBase 3 (T8030). Other camera and hub combinations are unverified.

```yaml
cameras:
  yard:
    type: eufy
    group: homebase
    eufy:
      account: home
      device: yard
      followLiveView: true
```

The SDK must identify a separate hub with a P2P connection and a unique channel for the camera. The hub must send [viewer counts](https://github.com/abz2much/anker-eufy-security/blob/main/docs/protocol/media.md) on that channel. Rosetta Cam listens on the hub so it won’t keep a standalone battery camera awake.

The adapter checks the cloud inventory roughly every ten minutes, including when it initially finds no matching hub. If a camera moves, the adapter stops following the old channel before using the new one. An incomplete inventory pauses live-view monitoring and triggers another check after 30 seconds. These checks do not wake the camera.

Viewer counts don’t identify a person or app. **Any external viewer can cause live pictures to reach the NVR**, where they may be recorded. The worker never forwards app credentials or takes control of another viewer's session.

An external viewer starts a separate video pull or shares Rosetta Cam's existing pull. The worker subtracts its own viewer from the count. Closing the last external view releases this demand. An overlapping motion hold or authorized viewer can keep the stream open. The follow feature raises no ONVIF motion alarm and is independent of `motionHold`. The `maxLive` battery limit still applies. A lost control connection clears external demand. If a notification is missed, the view can be missed or continue until the hard limit. Open the app after the proxy is online when testing.

## Pair in Docker

Use a Eufy account that can view the cameras and receive motion notifications. Prefer a dedicated shared account if it has the required permissions. The account country must match the Eufy region. Allow outbound HTTPS to Eufy and Google, and TLS to Google push on TCP 5228. The worker uses Eufy cloud notifications. A HomeBase address alone cannot authenticate it. Live video additionally needs Eufy SDK connectivity to the selected camera or station. The SDK resolves the route from account data. The adapter disables LAN discovery broadcasts and does not guarantee a LAN-only path.

You’ll need Docker, OpenSSL and the [Eufy example](../examples/eufy.yaml). Run these commands from the repository root as a non-root user. If you downloaded just the YAML, run them in its directory and change `examples/eufy.yaml` to `eufy.yaml`.

Replace `192.0.2.10` in the first line with your Docker host’s LAN IPv4 address. Your recorder needs to reach that address on TCP ports 8081 and 8555. Restrict those ports to trusted clients because ONVIF HTTP and RTSP traffic is unencrypted.

Run this once to prepare the configuration and secrets. Keep the encryption key for future restarts and upgrades.

```sh
export RC_IP=192.0.2.10
export RC_DIR="$HOME/.config/rosetta-eufy"
umask 077
mkdir -p "$RC_DIR/data" "$RC_DIR/secrets"
(set -C
  sed "s/192\\.0\\.2\\.10/$RC_IP/" examples/eufy.yaml > "$RC_DIR/eufy.yaml" &&
  openssl rand 32 > "$RC_DIR/secrets/eufy.key" &&
  openssl rand -hex 16 > "$RC_DIR/secrets/yard.password"
)
```

Edit `$RC_DIR/eufy.yaml` before starting. Check `country` (the example uses `US`) and the camera names. To show live video in Protect when someone opens the camera in the Eufy app, see [Follow Eufy live view](#follow-eufy-live-view).

Start the container and follow the pairing prompts.

```sh
docker run -d --name rosetta-cam --read-only \
  --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges \
  -e ROSETTA_CAM_CONFIG=/config/eufy.yaml \
  -v "$RC_DIR/eufy.yaml:/config/eufy.yaml:ro" \
  -v "$RC_DIR/secrets:/run/secrets:ro" -v "$RC_DIR/data:/data" \
  -p "$RC_IP:8081:8081/tcp" -p "$RC_IP:8555:8555/tcp" \
  ghcr.io/andrewmunsell/rosetta-cam:latest run
docker exec -it rosetta-cam /rosetta pair eufy home
docker restart rosetta-cam
docker logs --tail 20 rosetta-cam
```

An unpaired account initially reports denied access. Pairing prompts for an email, hidden password, any CAPTCHA or verification code and a camera number for each configured alias. Choose distinct cameras. The session is saved only after all selections succeed. Restarting restores the session without a password. With interactive-only setup, a rejected or expired session requires pairing again.

For the sample, manually adopt `$RC_IP:8081` with username `rosetta` and the separate password in `yard.password`. The stream is `rtsp://<host>:8555/yard`. The [Protect guide](protect.md#adopt-the-virtual-camera) shows where to find Advanced Adoption. Use **Basic** or **All** for motion events.

### Verify the connection

1. Watch for `sleeping motion=false` after the initial offline transition. This means the push client logged in. It does not establish the camera's physical health or power state.
2. Check that the recorder shows **Camera sleeping**. An unavailable slate indicates loss of push coverage or an account problem. A brief initial sleeping frame can precede the first health report.
3. Trigger a real detection and confirm a notification in the vendor app. Look for `motion=true` followed by `motion=false` in the monitor log and a matching alarm on the NVR. Check for `waking`, `live` and a return to `sleeping`. Confirm the actual pictures in the recorder since the log reports source state. Each accepted pulse resets `policy.alarmTimeout` (10 seconds by default). Confirm clocks and notification settings if no pulse arrives. An initial false state alone proves only that a subscription was created.

The worker accepts visual detections recognized by the pinned SDK, including motion and person detections. Unknown events, unassigned cameras and station-only alerts without an assigned camera identifier are ignored. The event channel carries no thumbnail, audio or video. Only authorized pulls send video over a separate private socket. Offline periods may lose events.

## Accounts, storage and recovery

- One Node.js worker shares one push connection across the cameras of each referenced Eufy account. Unused accounts start no worker. The Go supervisor uses a private inherited Unix socket, a versioned [Protobuf schema](../internal/worker/wire/worker.proto), bounded messages and queues, a heartbeat and capped retry backoff.
- Use one writable directory and one separately mounted **32-byte binary key** per account. The private SQLite file contains an AES-256-GCM encrypted payload with a stable client identity, camera mappings, cloud session and push credentials. The account name and country are authenticated. Preserve the original name, region and key across restarts. Keep the key outside the data volume and back it up separately. A running worker necessarily has access to both.
- Only one writer can use a state directory. After an authentication denial the worker exits, so repeat the pairing command and restart. To change mappings while a healthy worker holds the lock, stop that instance and run the same image with the same mounts and user in the foreground using `-it` and `pair eufy home` in place of `run`. Restart the original service afterwards. Never replace a key to fix an access error. Preserve corrupt or unreadable state. If the key is lost, revoke the old session in Eufy and pair in a fresh directory with a new key.
- Kubernetes uses the same image, one replica and one container. Mount the YAML from a ConfigMap, separate keys and ONVIF passwords from Secrets, and a writable volume with SQLite file locking for `/data`. Set `ROSETTA_CAM_CONFIG`, use a single-writer rollout strategy such as Recreate and match Service ports to advertised ports. For [unattended startup](account-files.md#kubernetes-and-gitops), mount the account credentials file too. For interactive setup, run `kubectl exec -it <pod> -- /rosetta pair eufy home` and restart the workload after pairing.

## Development and tests

Use Node.js 24.5+ with built-in TypeScript support, Go 1.26+ and the [native media build prerequisites](media.md#development-and-verification). The Docker build installs the [unofficial Eufy SDK](https://github.com/mega-yfue/eufy-sdk) from the adapter's own lockfile. SDK 0.8.0's high-level device inventory can contact battery cameras. The [live adapter](../adapters/camera/eufy/src/live.ts) uses the pinned SDK’s internal `registry.getDevices(false)` to populate its cache without the P2P parameter sweep. It requires an exact serial match before requesting the camera handle. Check this private interface on every SDK upgrade. The [SDK regression tests](../adapters/camera/eufy/test/live.test.ts) exercise the actual registry with substituted HTTP and verify that no refresh callback runs.

The SDK live client uses a copy of the restored session in memory. Each pull has a separate lifetime from push delivery. The worker accepts H.264 or HEVC access units and caches parameter sets for keyframes that omit them. AV1, audio, talkback and recorded clip retrieval are unsupported.

```sh
(cd adapters/camera/eufy && npm ci --ignore-scripts && npm run check && npm test)
ROSETTA_EUFY_TEST=1 make test
```

The [integration tests](../adapters/camera/eufy/integration_test.go) replace vendor network calls with fixtures. They restore encrypted state, decode a detection through the SDK and check the authenticated ONVIF alarm and clear. The live tests verify one wake and one stop for both hold expiry and early source completion. An authenticated RTSP decoder follows the switch to HEVC input transcoded to H.264 and back to sleep. `ROSETTA_EUFY_TEST=1` makes missing prerequisites a test failure. The snapshot test sends two requests through the worker and checks that each skips a dependent frame, keeps the keyframe’s timestamp and stops the SDK pull. The [scheduler tests](../snapshot_test.go) advance a virtual clock to verify calibration, first-keyframe cancellation and privacy. The [profile tests](../virtualcam/profiles_test.go) verify the updated background on RTSP and ONVIF. For native pairing point `ROSETTA_CAM_CONFIG` at a YAML file with local paths and run `go run ./cmd/rosetta pair eufy home`, then `go run ./cmd/rosetta run`.
