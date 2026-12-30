# NVR × camera platform support

[Quick start](../README.md) · [Proposal](proposal.md) · [How to deploy](delivery.md) · [Recorder trigger evidence](architecture.md#recorder-trigger-evidence)

**Virtual camera preview.** ONVIF and RTSP are available for simulated sources and the [Eufy adapter](eufy.md). Eufy motion video requires per-camera opt-in. All entries describe Rosetta Cam's scope, independent of features available in other software. Every supported pairing must work in **one container**, including mixed installations.

## Does opening the NVR app wake the camera?

**No. Live-view wake from the NVR app is unsupported in v1.** An ONVIF request, a snapshot or an RTSP reader always remains passive. Motion, source availability or explicitly authorized in-process demand can start video.

| NVR | Simulator | Eufy via HomeBase | Eufy standalone | Other camera platforms |
| --- | --- | --- | --- | --- |
| UniFi Protect | Unsupported | Unsupported | Unsupported | Unsupported |
| Frigate | Unsupported | Unsupported | Unsupported | Unsupported |
| Other NVRs | Unsupported | Unsupported | Unsupported | Unsupported |

UniFi Protect is the first recorder test target. The [Protect API review](architecture.md#recorder-trigger-evidence) did not establish a per-camera viewer signal. Rosetta Cam v1 includes no native app wake integration for any NVR. Frigate is listed to avoid confusion with the [separate Frigate bridge](https://github.com/ljlongwing/eufy-frigate-battery-bridge). Its behavior does not establish Rosetta Cam compatibility.

## Does opening the Eufy app show live video on the NVR?

| Camera and recorder | Follow Eufy live view |
| --- | --- |
| T8160 via T8030 and UniFi Protect | Verified with [`followLiveView`](eufy.md#follow-eufy-live-view) enabled |
| T8160 via T8030 and other NVRs | Untested |
| Other Eufy combinations | Unsupported |

On December 29, 2026, the HomeBase viewer count went from one to two during a separate pull, then back to one and zero as each viewer left. The app kept playing. In the integrated test the proxy received live video 2.86 seconds after the viewer signal, both apps displayed video, and closing or backgrounding Eufy returned the proxy to sleep. Motion stayed false. This measures source startup, not display latency. Opening Protect alone still cannot wake the camera.

## Which stream qualities are available?

One ONVIF device can publish [multiple profiles](configuration.md#stream-qualities-and-main-stream). Rosetta Cam advertises the chosen main profile first. [Protect 7.4.119](protect.md#verify-high-and-low-streams) opened two profiles after re-adoption. More than two profiles, a lower-resolution main profile in Protect, and profile selection by other NVRs remain **untested**.

| Camera platform | Selectable source qualities | Multiple ONVIF outputs |
| --- | --- | --- |
| H.264 / H.265 simulator | `default`, `high`, `medium`, `low` | Verified with independent readers |
| JPEG simulator | `default` | Shared input |
| Eufy T8160 via T8030 | `default` only. Native quality selection unsupported | Two verified in Protect and with independent readers |

The [simulator test](../virtualcam/profiles_test.go) selects a lower resolution as main and checks the decoded source markers on three simultaneous streams. Both selected source qualities share one wake.

On December 29, 2026, authenticated ONVIF requests for the paired Eufy camera returned the 1280×720 main stream and 640×360 preview. Two RTSP readers decoded 226 and 112 frames respectively across a single external live view. Both returned to their sleeping loops on the original connections. Protect's existing reader stayed connected. This test used the CPU image and one Rosetta Cam pull.

## Variable frame rate

Rosetta supports [dynamic timing per camera](configuration.md#dynamic-timing-per-camera). The default `auto` requires an explicit request from every reader of the profile. It makes no inference from the recorder brand, HTTP headers, RTCP reports or a successful connection.

| Reader and camera | Explicit request observed | Evidence and recommended setting |
| --- | --- | --- |
| UniFi Protect 7.4.119, Yard simulator | No, on either profile | **Live and recorded playback verified** with dynamic timing forced. Use `always` to enable it on a tested installation. |
| UniFi Protect 7.4.119, Eufy T8160 via T8030 | No, on either profile | **Live viewing confirmed** with `dynamicTiming: always` and `fps: auto` on both profiles. Recorded playback of Eufy footage remains unverified. |
| Authenticated test client, H.264 simulator | Yes | `auto` verified at 1 fps sleeping and 10 fps live. Joining with a second ordinary reader restored 20 fps. Removing it restored 1 fps while asleep. |
| Other NVRs | Untested | Keep `auto` until live view and recordings are tested. Use `never` to enforce fixed output. |

**Eufy field test, December 29, 2026.** The first external live view on a T8160 connected through a T8030 produced a [measured rate](configuration.md#frame-rate-per-stream) of 15 fps. Only the automatic main stream restarted. Protect reconnected and the 5 fps preview stayed available. A second view reused the result without another restart. With `dynamicTiming: always`, independent RTSP decoders observed 1 → 15 → 1 fps on the main stream and 1 → 5 → 1 fps on the preview. Both waking snapshots matched their sleeping backgrounds. [Loopback tests](../virtualcam/trigger_test.go) cover motion first and app view first with fixed output.

After switching both Eufy profiles to `fps: auto`, the first live session measured the shared input at 15 fps. High and Low each restarted once at 15 fps. The next session reused that rate without another restart. The operator confirmed the setup worked in Protect.

**Protect field test, December 29, 2026.** The same adopted Yard camera ran a temporary simulator with the override forced. An independent decoder measured 1 → 10 → 1 fps on High and 1 → 5 → 1 fps on Low. The operator confirmed normal live viewing and replay of the motion sequence in the Protect app. This does not establish playback on every client, firmware version or recording mode. [Ubiquiti's third-party camera guide](https://help.ui.com/hc/en-us/articles/26301104828439-Third-Party-Cameras-in-UniFi-Protect) does not document dynamic timing negotiation.

[Genetec Security Center](https://techdocs.genetec.com/r/en-US/Security-Center-Video-Unit-Configuration-Guide-5.12.1.0/Configuring-Axis-units-for-Zipstream) supports dynamic FPS with certain Axis cameras. That integration does not establish support for a generic ONVIF camera. [Axis describes playback compatibility issues](https://whitepapers.axis.com/en-us/axis-zipstream-technology) on some recording systems even with standards-compliant video.

## Which features work together?

Read across one pairing. Motion video means the picture switches to live footage on a camera event. An ONVIF alarm means the NVR receives and clears the motion event. Either can succeed independently.

| NVR | Camera platform | Adoption | Continuous video | Motion video | ONVIF alarm | NVR live-view wake |
| --- | --- | --- | --- | --- | --- | --- |
| UniFi Protect 7.4.119 | [Simulator](protect.md#verified-motion-events) | Supported | Untested | Supported | Supported | **Unsupported** |
| Frigate | Simulator | Untested | Untested | Untested | Untested | **Unsupported** |
| UniFi Protect 7.4.119 | [Eufy T8160 via T8030](protect.md#verify-high-and-low-streams) | Supported | Untested | Untested | Untested | **Unsupported** |
| UniFi Protect | Eufy standalone | Untested | Untested | Untested | Untested | **Unsupported** |
| Frigate | Eufy via HomeBase | Untested | Untested | Untested | Untested | **Unsupported** |
| Frigate | Eufy standalone | Untested | Untested | Untested | Untested | **Unsupported** |

**Eufy field check, December 29, 2026.** A US account with a HomeBase and a T8160-series camera paired and restored its encrypted session with SDK 0.8.0. The CPU image served an existing Protect 7.4.119 camera identity. Both ONVIF and RTSP reconnected after upgrading. A real push triggered the live source in 2.9 seconds. The source returned to sleep at the 12-second hold limit and the RTSP connection stayed open. Protect displayed a motion event. Capture of the beginning of the motion, sustained recording and a direct LAN route remain unverified.

On the same UNVR with UniFi OS 6.1.7, we removed and re-adopted the paired virtual camera using build `6552e24`. Recording Manager showed High and Low at 1280×720 and 640×360. The service logged two Media2 stream URI requests and two authenticated RTSP setup paths. Both sessions stayed connected with zero live transcoders while the camera slept.

**Independent decoder check.** A controlled motion pulse started a real HEVC pull from the same camera. An authenticated FFmpeg reader decoded 175 H.264 frames on one connection, including the changing live image. The final ten decoded frames matched the original sleeping loop. The live encoder exited. This check used an isolated loopback reader.

The [SDK fixtures](../adapters/camera/eufy/integration_test.go) verify ONVIF alarm and clear in both event-only and opt-in video modes. The [two-camera test](../virtualcam/multicam_test.go) verifies separate endpoints on one IP in a single proxy. Multi-camera adoption on one IP remains **untested** for both Protect and Frigate. See [addressing options](protect.md#more-cameras-in-the-same-container).

Simulated remote wake is available in tests, and the library exposes a timed wake API. No wake command is exposed by the application.

- **Supported** means the feature passed end-to-end testing for the listed versions. Link the evidence.
- **Unsupported** means Rosetta Cam does not offer the feature for that combination. Give the reason, including missing adapter, unavailable remote wake or missing recorder trigger.
- **Untested** means compatibility has not been established. Do not rely on it.

Unlisted NVRs have no verified compatibility. Other camera platforms are unsupported until their adapters ship. A self-wake-only device must show **Unsupported** for both manual and NVR-triggered wake even when motion video works.

## Simulator coverage

The [native worker tests](media.md#development-and-verification) cover software transcodes from JPEG, H.264 and HEVC. The [encoded loopback scenario](../virtualcam/encoded_test.go) checks one RTSP reader through codec and resolution changes, dropped video, recovery and authenticated previews. The Intel image has been checked under emulation for missing-device handling and explicit software fallback. Hardware execution and NVR compatibility with this new pipeline remain unverified.

The [wire tests](../virtualcam/interop_test.go) use real authenticated SOAP, PullPoint and RTSP/TCP sessions on loopback. An FFmpeg decoder verifies the transition from a sleeping card to animated video and back. The self-waking scenario attaches to two source sessions across an outage with zero wake commands. The two-reader soak checks 100 cycles with no reconnects or additional wakes. This evidence covers the software path only.

| Simulated recorder | Simulated source | Passive snapshots | Live video trigger | Explicit viewer request |
| --- | --- | --- | --- | --- |
| Passive | Remote wake | No wake | Motion | Denied |
| Passive | Self-wake only | No wake | Source announces availability | Denied |
| Demand enabled | Remote wake | No wake | Motion or authorized session | Bounded by lease |
| Demand enabled | Self-wake only | No wake | Source announces availability | Unsupported |

Run `go run ./cmd/rosetta simulate` to exercise both recorder roles and source types. [Core tests](../proxy_test.go) and [failure tests](../reliability_test.go) cover edge cases such as contention, deadlines and replay.

## Updating the matrix

For every release, publish a row for every named NVR and camera platform combination. Split rows when model, hub, firmware, client or connection mode changes the result. Record the Rosetta Cam version, image variant, adapter versions, NVR and app versions, camera and hub models, firmware, test date and a redacted report. Preserve results for previous releases.

Only mark NVR live-view wake **Supported** after proving all three steps on the same pairing.

1. A deliberate app view produces the correct recorder signal and passes the [negative controls](architecture.md#recorder-trigger-evidence).
2. The camera accepts remote wake, and live frames reach the correct NVR view while the recorder stays connected.
3. Closing the view or losing the client releases demand within the documented bound. Other active viewers and motion holds continue to work.

Keep this feature **Unsupported** whenever Rosetta Cam disables the trigger. Never infer support from either adapter in isolation, a simulator, a different recorder client or an upstream project.
