# Architecture and security

[Getting started](../README.md#getting-started) · [Proposal](proposal.md) · [Support matrix](support-matrix.md) · [Deployment and delivery](delivery.md)

## Current virtual cameras

The [working implementation](../README.md) binds one [passive recorder](../virtualcam/device.go) per virtual camera. The core accepts JPEG, H.264 and H.265 and delivers motion edges independently. The [media pipeline](media.md) loops cached sleeping, waking and unavailable cards and starts one native libav worker per live output. Each [profile](configuration.md#stream-qualities-and-main-stream) maintains its own RTSP clock across transitions. Readers of the same profile share the output. Authenticated snapshots return profile-sized status artwork while idle. During live video they return the camera JPEG or a 480×270 preview decoded from H.264 or H.265.

The recorder reads the mounted secret at startup. It opens its ONVIF service and optional discovery responder after the first complete keyframe on every profile. The device exposes the configured profiles through a read-only subset of Device, Media, Media2 and Events. The time query and enabled discovery responses are public. SOAP supports WS-Security UsernameToken PasswordDigest and HTTP Digest. JPEG requests use HTTP Digest. RTSP uses Digest with interleaved TCP. HTTP and RTSP do not encrypt the payload. Restrict these services to a trusted network. No network request has permission to wake the source.

Startup waits for the cached status clips. If a live worker fails, the recorder sends a cached status image and can retry at a fresh keyframe. The [configuration guide](configuration.md#onvif-devices) describes the bind addresses, identity, ports and secret format.

The [Eufy worker](eufy.md) supports interactive pairing, [file-based provisioning](account-files.md), encrypted storage, push events and motion video. The [worker protocol](../internal/worker/wire/worker.proto) keeps optional binary video on a separate socket. Go and Node both restrict media access to cameras assigned to the account. Following external viewers requires separate per-camera permission. The rest of this document includes planned controls and future vendor integration.

## Ownership and dependency boundaries

Use one repository and version the initial release together. Keep the public Go API small and keep generated transport types out of it.

```text
go.mod, go.sum                  public module and first-party Go commands
rosettacam.go                   Proxy, Config, Camera, CameraAdapter, RecorderAdapter
model/                          IDs, capabilities, events, demand, frames and errors
cmd/rosetta/                    run, init, pair, validate, doctor, status, wake
internal/
  policy/                       clocks, leases, budgets and hub arbitration
  media/                        slates, decoder, frame clock, encoder and snapshots
  recorder/onvif/               device, media, events, optional discovery
  recorder/rtsp/                authentication, RTP and reader lifecycle
  adapters/                     worker supervisor, registry and RPC clients
  config/                       strict schema, migration and secret references
api/{camera,recorder}/v1/       two protobuf services and compatibility tests
adapters/camera/eufy/           TypeScript package with its own lockfile
adapters/recorder/              optional integrations, one package per protocol
testkit/                        synthetic adapter, video fixtures and NVR client
deploy/                         image builds, Compose examples and Helm chart
docs/                           adapter guide, operations, security and test matrix
```

A Go consumer creates a proxy with validated settings, registers camera and recorder adapters, starts it with a cancellation context and requests bounded wakes by local camera ID. It can receive typed events and status without parsing logs. Provide an executable example with a fake source and recorder. Inject the clock and media backend for tests. Transcoding requires the native `rosetta-media` helper bundled in both image variants.

### One container, independent workers

The Go daemon supervises all adapter and media processes inside **one container**, regardless of how many platforms are configured. ONVIF/RTSP runs in the daemon. Each configured vendor account, hub or recorder integration gets a supervised child process shared by its assigned cameras. No Docker socket, orchestration API or companion service is needed.

- Package reviewed workers in separate read-only directories under `/opt/rosetta/adapters`. A build-time manifest maps allowed type names to fixed entry points, protocol versions and supported capabilities. Configuration cannot provide commands, arguments, executable paths or package URLs.
- Read manifest metadata without importing SDKs. Start only enabled instances. For example, without Eufy the Eufy worker never runs. Keep vendor dependencies out of the Go module. Bundle only production dependencies and share compatible runtimes across workers.
- Isolate failures per instance. On a worker crash revoke its leases, show an unavailable image on affected cameras and keep unrelated sessions alive. Retry transient failures with capped backoff. Stop on authentication challenges. On termination stop accepting work, release vendor sessions, close sockets, terminate and reap children within the shutdown deadline.
- Use explicit pairing and configuration reload through the local CLI. Validate changes before applying them and restart only affected workers. Preserve virtual camera IDs and ongoing sessions on untouched sources. A new platform added in a later release requires upgrading the single image.

## Translation through the core

The camera and recorder interfaces depend only on the shared model. Enforce that import rule in CI. Neither side may call the other directly. Resolve a recorder's local device ID to a virtual camera, then resolve that camera to an adapter instance and its local source alias. Keep mappings explicit and reject ambiguous or unauthorized bindings at startup. Treat the mapping as the permission boundary. Recorder extensions have no wake permission by default. They cannot assert camera motion or choose the target source directly. Many recorders can reference one virtual camera.

| Incoming signal | Core decision | Outgoing action |
| --- | --- | --- |
| ONVIF GetProfiles, GetStreamUri or GetSnapshotUri | Read cached virtual profile | Return a stable proxy URI or local metadata. No vendor command. |
| RTSP PLAY on the recording path | Attach a passive reader | Serve the current slate or live video. |
| Authorized CLI wake or PLAY on a separately enabled wake-on-access endpoint | Create an expiring demand for that caller | Ask the camera adapter to start, join an existing pull or report that remote wake is unsupported. |
| Explicit cancellation, timed expiry or direct viewer disconnect | Remove only that caller's demand | Stop the source when no other viewer or motion hold remains. |
| Camera motion or media available | Normalize the signal, check source policy and identify interested recorders | Deliver a motion alarm only for actual motion. Acquire media if allowed. |
| Scheduled background refresh | If idle, call `CaptureSnapshot` once. The camera adapter owns capture and cleanup. Live demand takes priority. | Give each mapped `BackgroundRenderer` a private copy for blurred status artwork. Ordinary recorder ports stay on the sleeping feed. |
| Future ONVIF control such as PTZ | Validate permission and advertised capability | Invoke a typed camera operation or return an unsupported fault. |

The supervisor creates an anonymous Unix socket pair and passes only the worker end to its child as file descriptor 3. Bind the camera allowlist and role to the supervised instance, validate its protocol handshake and reject unexpected peers. Never publish adapter RPC ports or require user-managed socket mounts.

### Camera adapter

Describe independent capabilities such as remote wake, self-wake, motion events, stored snapshots and continuous media. Support a cloud API, local hub, vendor push stream or intermittent RTSP source behind the same interface. A self-waking camera can announce a ready stream and let the proxy attach without issuing a wake. A source that only yields clips must declare that limitation. Never present historical clips as live footage.

| Operation | Contract |
| --- | --- |
| GetCapabilities | Negotiate protocol version, assigned camera aliases, input codecs, wake support, motion semantics, power type, shared resource limit and maximum stream duration. Serve from cached configuration. |
| WatchEvents | Stream health, motion start/end or pulse, source ID, event ID, optional vendor timestamp and receipt time. Report gaps after reconnect. |
| OpenLive | Accept alias, lease ID, reason, deadline and mode (attach only or allow wake). Return bounded encoded video access units with codec, configuration, keyframe flag, sequence and optional timestamp. |
| Renew / Close | Idempotently change or release the lease. A dropped control connection or expired lease also stops the vendor pull. |
| GetStatus | Return cached health and typed failures such as busy, offline, rate limited, needs pairing or unsupported. |

Use separate control and media connections so a stalled decoder cannot block alarms or cancellation. Limit message sizes, queue length, pixel count and concurrent sessions. Drop stale video through the next usable keyframe on overflow. Ignore frames from obsolete leases. Disconnect slow consumers individually. Reject mismatched protocol majors before touching a camera. Test additive changes with Buf and a reference adapter in CI.

### Recorder adapter

The built-in ONVIF/RTSP implementation translates protocol requests into the operations above. An optional recorder adapter can supplement this path using the recorder's own API. The core calls its status and event methods. Demand is a separate optional capability exercised by a simulator in the first release. A recorder extension failing or restarting must leave standard ONVIF, RTSP and unrelated viewing leases intact. Keep simple compatibility settings such as advertised addresses and topic mappings in configuration. Add an executable adapter only when protocol logic or credentials are required.

- **ExchangeDemand** is a proposed bidirectional stream for qualified integrations. It carries request, renewal and release, each scoped to a recorder instance, camera alias and opaque session ID. The core assigns a short expiry, caps renewals, rate-limits the instance and returns accepted, denied, busy or unsupported. Deduplicate retries and discard out-of-order or stale signals. A disconnect cannot leave a camera streaming indefinitely.
- **UpdateStatus / DeliverEvent** allow authorized state feedback and, where needed, native event delivery. Send each alarm once per recorder over the configured route. Preserve origin and event IDs. Never interpret an alarm echoed by the NVR, an automatic preview, snapshot polling or a recording subscription as a human viewer.
- **Recorder API credentials** are scoped to the configured recorder worker. Supply a separate least-privileged API token, verify the recorder certificate and permit access only to mapped cameras. No vendor credentials, arbitrary camera commands, raw media or administrative privileges cross this interface.

### Recorder trigger evidence

**Decision for v1 — no automatic wake from opening a recorder app.** The core rejects recorder demand by default. Document the result for each pairing in the [support matrix](support-matrix.md). The simulator runs under test configuration only. A subscription to an event feed, an open RTSP connection or a change in stream quality cannot confer wake permission.

| Evidence reviewed | What it establishes |
| --- | --- |
| [Protect live views, 7.4.114](https://developer.ui.com/protect/v7.4.114/get-v1liveviews) | Saved layouts, camera slots and cycling settings. A camera appearing in a layout is insufficient evidence of viewing. |
| [Protect viewers, 7.4.114](https://developer.ui.com/protect/v7.4.114/get-v1viewers) | Viewer devices, model identifiers and stream capacity. These records do not establish a person's current viewing session. |
| [Protect event subscription, 7.4.99](https://developer.ui.com/protect/v7.4.99/get-v1subscribeevents) | Generic event add/update messages with a device and timestamps. The reviewed documentation does not identify a per-camera live-view start or stop event. |
| [uiprotect event types](https://github.com/uilibs/uiprotect/blob/main/src/uiprotect/data/types.py#L221-L313) | The inspected third-party enumeration includes motion and connection events. It contains no explicit live-view session start/end pair. This is corroborating evidence only. |

No live recorder test has been performed. The review does not exclude undocumented behavior. A future adapter must provide its exact signal source, recorder and client versions, redacted examples and repeatable tests before gaining wake permission.

1. Correlate deliberate opens, closes, camera changes and simultaneous viewers with specific virtual camera IDs. Demonstrate a bounded end condition, including client crashes and lost updates.
2. Replay dashboard previews, background recording, device adoption, snapshots, motion notifications, playback and reconnects as negative controls. Require zero wake requests in these cases.
3. Test duplicates, reordered messages, missing events and unknown versions. Reject ambiguous requests, expire existing leases and retain the passive ONVIF stream. Publish results per version. Keep the integration disabled for unqualified versions.

A separate opt-in direct RTSP endpoint has a simpler contract. Any authorized PLAY there explicitly requests a bounded wake, including automated access. It makes no claim about who is watching. Use separate credentials and never expose that endpoint to the recorder through ONVIF.

## Camera lifecycle

Treat **motion**, **permission to stream** and **video availability** as separate states.

- **Sleeping.** Output a static slate. Discovery, playback on the recorder path, reconnects, snapshots and probes use local data only.
- **Waking.** Emit an alarm on the first accepted motion edge, even if the hub is busy. Deduplicate events and start one bounded pull. Show a waking slate until the first valid decoded frame. Reject stale events after reconnect.
- **Live.** Share the pull across all reasons. A new event extends the motion deadline. A manual wake does not manufacture an alarm. End the alarm on a matching clear or a documented pulse timeout, independently of any remaining viewer.
- **Stopping.** When demand expires, cancel the pull, flush input, clear live frames and resume the static slate. Honor the source's shorter limit and enforce a cooldown after a hard stop.
- **Unavailable.** On timeout, stalled frames, lost event channel or failed authentication, expose the specific fault in local status. When video is unavailable, use a fault slate and keep serving RTSP. Retry transient failures with bounded backoff and jitter only while demand remains. Require intervention for pairing challenges.

Start testing with a 15-second first-frame timeout, 30-second motion hold after the last event, 60-second manual view, 120-second hard limit and 30-second post-limit cooldown. Tune from measured latency and battery use. Apply per-camera rolling budgets across all triggers. Count and surface denied requests. Never blindly extend an SDK battery limit.

Give motion priority over direct viewers within a constrained hub. For competing motion, protect a short minimum dwell, queue only fresh requests, expire stale requests and report missed video. Start with one pull per unverified hub. The [new SDK describes concurrent streams](https://mega-yfue.github.io/live-media), while the [earlier bridge](https://github.com/ljlongwing/eufy-frigate-battery-bridge) reports one. Raise the limit only after confirming stream isolation with two distinguishable sources.

## Media and ONVIF

1. Accept complete H.264 or H.265 Annex B pictures or individual JPEGs. Start live video at a usable keyframe. Scale and letterbox in the native worker. Rebuild scaling resources on geometry changes.
2. Use a Go clock for both cached clips and live video. The provisional output defaults to 1280×720 at 10 fps, with a one-second GOP and no B-frames. [Measure resolution and frame rate](media.md#measuring-the-first-live-input) together per input quality, including private video for scheduled snapshots. Apply overrides per profile and restart each changed RTSP path once. Release the live worker on sleep. Share generic status clips per output configuration and backend. Keep personalized sleeping and waking images private to each profile.
3. Packetize the encoder output once and fan it out with [gortsplib](https://github.com/bluenviron/gortsplib). Keep the track, SSRC and 90 kHz RTP timeline across normal transitions. Send parameter sets with keyframes. Update the stream description when parameters change after fallback. A proxy restart may require NVR reconnection.
4. Implement a narrow [ONVIF service surface](https://www.onvif.org/profiles/specifications/) using Go HTTP/XML, typed messages and fixtures. Support device identity, time, services and capabilities, Media profiles, stream and snapshot URIs, plus Events properties, PullPoint creation, PullMessages, synchronization, renewal and unsubscribe. Test the `tns1:VideoSource/MotionAlarm` topic, true/false edges and initial state. Bound queues and subscriptions. Advertise only working operations. Add Media2 methods as recorder traces require.

Use a stable generated UUID, serial and locally administered hardware identity per camera, persisted in non-secret configuration. Derive advertised service and stream URLs from explicit public addresses, never HTTP Host headers or pod IPs. Keep the recorder path passive. An optional separate viewer path requests a timed lease only on authorized PLAY, never DESCRIBE, and stays out of advertised recorder profiles.

Target tested interoperability. [Profile T](https://www.onvif.org/profiles/profile-t/) has additional mandatory features. Make no formal conformance claim.

## Eufy implementation

Use a supported Node.js LTS satisfying the [SDK requirements](https://github.com/mega-yfue/eufy-sdk). Pin a reviewed release and test it with the exact camera, firmware, account region and HomeBase. The adapter owns the following work.

- Pair through an interactive local command using the [SDK login flow](https://mega-yfue.github.io/getting-started). Handle CAPTCHA and 2FA in that session. Store an independent, stable client identity and country per account. Use a dedicated shared account where the required permissions work.
- Check inventory at pairing and [prepare a cloud-only client](eufy.md#camera-startup) in the background for the next authorized pull. Map only selected devices to opaque aliases. The [connectivity guide](https://mega-yfue.github.io/connectivity) says enumeration can contact sleeping devices. Test SDK startup, reconnect and background behavior separately. Never poll the device list for health.
- Subscribe to vendor events, map supported detections to motion, preserve original classifications locally and consume [live video access units](https://mega-yfue.github.io/live-media) directly. Stop the SDK handle on release and measure its actual linger. No second RTSP server inside the adapter.
- Honor vendor backoff and surface expired sessions. If the SDK cannot provide safe persistence, reliable events or clean stream shutdown, stop the Eufy release and evaluate alternatives inside this adapter. The core stays independently testable.

## Credentials and trust

**The container is the trust boundary.** A worker process separates dependencies and failures. Processes running under the same Linux identity can potentially access each other's files. Treat every bundled worker and media binary as trusted code. Keep the executable registry immutable, vet dependencies before release and prohibit loading user-supplied plugins. Keep secrets out of global environment variables, arguments and RPC metadata. Give each worker only its assigned secret references and state directory in its configuration. These scopes limit accidental disclosure. A compromised process could access other credentials in the container.

| Material | Owner and lifecycle |
| --- | --- |
| Virtual camera login | Core managed. Generate a unique high-entropy credential per camera, stored in a restricted file or mounted secret. Scope access to that camera, including snapshots and subscriptions. Allow a second credential during rotation, then revoke the old one and close its sessions. |
| TLS identity | Core managed. Accept mounted certificate and key or generate a local certificate with configured names and a printable fingerprint for enrollment. Keep identity stable across upgrades. Validate expiry and support replacement. |
| Vendor login and session | Account worker managed. Use interactive login or an optional read-only `credentialsFile` per account. Restore encrypted sessions when possible. Never retain challenge codes. |
| Session encryption key | Generate a separate random 256-bit key per account. Keep it outside the state volume. Prefer a read-only mount for provisioned keys. Use a standard authenticated-encryption implementation such as Node crypto AES-256-GCM with a fresh nonce per write, versioned key ID and account-bound metadata. Encrypt before any persistent write. |

**Adapter selection.** The YAML `type` selects a typed options section on each camera or recorder. Keep new options inside that section. Add account declarations under `adapters.<type>` only when needed. The compiled plan holds pairers indexed by adapter and account. The worker supervisor receives external-view permissions directly from the binding and treats the child’s settings as opaque. Source bindings supply quality defaults to the ONVIF output.

**Camera account contract.** Account-based adapters can embed [AccountFiles](../config/accounts.go) and use the document-wide path registry. The host passes local aliases and either explicit device IDs from camera configuration or a mapping file reference. The login is always a separate file reference or interactive input. The [shared worker helpers](../adapters/camera/shared/credentials.mts) read bounded JSON files independently, match the exact alias set and check returned device IDs before saving. Each adapter decodes its own `credentials` fields and supplies its own identity, authentication, inventory, renewal rules and encrypted storage. Adapters in other languages can use the same file contract and worker protocol. Only fixed denial codes can select host log messages. The container needs no orchestration-specific credential provider.

**Setup and recovery.** The local initializer writes owner-restricted files without printing secrets to logs. Put the host secret directory outside the checkout. Use the SDK's session storage interface after verifying it covers all sensitive writes. Use atomic updates, single-writer locking and private file modes. On a wrong key or corrupt state, preserve the file and report recovery steps. Rotate with both keys mounted, verify a re-read before retiring the old key and account for backups. If the key is lost, revoke the old session and pair again. Separate keys protect a stolen state volume. They cannot protect a compromised running adapter. Follow [OWASP storage guidance](https://cheatsheetseries.owasp.org/cheatsheets/Cryptographic_Storage_Cheat_Sheet.html).

**Network.** Prefer HTTPS and RTSPS with authenticated access. Test HTTP and RTSP Digest with the target NVR. Make cleartext transport and legacy WS-Security UsernameToken explicit per-camera compatibility choices, restricted to a trusted recorder network. Warn that Digest alone leaves video visible. Enforce nonce freshness, replay checks where supported, rate limits, XML size/depth limits and timeouts. Follow [ONVIF's authentication guidance](https://www.onvif.org/profiles/profile-s/profile-s-deprecation-qna/). No anonymous media or credentials in stream URLs.

**Operations.** Local administration uses a private control socket accessible via container exec. Separate viewer and administrative permissions. Avoid an exposed dashboard. Redact secrets, camera serials, raw vendor messages and media from logs and diagnostics. Pass FFmpeg fixed argument arrays, local pipes, restricted protocols and a minimal environment. Run non-root with a read-only root, bounded resources, no additional capabilities and no privileged mode. Never pass adapter credentials to media subprocesses. Limit filesystem and network access for child processes where supported and test enforcement on each target platform.
