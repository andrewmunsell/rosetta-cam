# Compatibility test results

The [support matrix](support-matrix.md) summarizes features by camera platform and recorder. These results document the equipment, settings and scope of each test.

## Camera and recorder tests

**Eufy field check, December 29, 2026.** A US account with a HomeBase 3 (T8030) and an eufyCam 3 (T8160) paired and restored its encrypted session with SDK 0.8.0. The CPU image served an existing Protect 7.4.119 camera identity. Both ONVIF and RTSP reconnected after upgrading. A real push triggered the live source in 2.9 seconds. The source returned to sleep at the 12-second hold limit and the RTSP connection stayed open. Protect displayed a motion event. Capture of the beginning of the motion, sustained recording and a direct LAN route remain unverified.

On the same UNVR with UniFi OS 6.1.7, we removed and re-adopted the paired virtual camera using build `6552e24`. Recording Manager showed High and Low at 1280×720 and 640×360. The service logged two Media2 stream URI requests and two authenticated RTSP setup paths. Both sessions stayed connected with zero live transcoders while the camera slept.

Protect displayed the motion alert. We haven’t verified the corresponding footage or the alarm clearing in Protect with this physical camera. The [simulator test](protect.md#verified-motion-events) confirmed both alarm edges and live video.

### Following live view in the camera app

On December 29, 2026, the HomeBase viewer count went from one to two during a separate pull, then back to one and zero as each viewer left. The app kept playing. In the integrated test the proxy received live video 2.86 seconds after the viewer signal, both apps displayed video, and closing or backgrounding Eufy returned the proxy to sleep. Motion stayed false. This measures source startup, not display latency. Opening Protect alone still cannot wake the camera.

### Stream quality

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

## Independent decoder and adapter tests

**Independent decoder check.** A controlled motion pulse started a real HEVC pull from the same camera. An authenticated FFmpeg reader decoded 175 H.264 frames on one connection, including the changing live image. The final ten decoded frames matched the original sleeping loop. The live encoder exited. This check used an isolated loopback reader.

The [SDK fixtures](../adapters/camera/eufy/integration_test.go) verify ONVIF alarm and clear alongside motion video. The [two-camera test](../virtualcam/multicam_test.go) verifies separate endpoints on one IP in a single proxy. Multi-camera adoption on one IP remains **untested** for both Protect and Frigate. See [addressing options](protect.md#more-cameras-in-the-same-container).

## Simulator coverage

The [native worker tests](media.md#development-and-verification) cover software transcodes from JPEG, H.264 and HEVC. The [encoded loopback scenario](../virtualcam/encoded_test.go) checks one RTSP reader through codec and resolution changes, dropped video, recovery and authenticated previews. The Intel image has been checked under emulation for missing-device handling and explicit software fallback. This check does not establish hardware acceleration on a physical Intel GPU.

The [wire tests](../virtualcam/interop_test.go) use real authenticated SOAP, PullPoint and RTSP/TCP sessions on loopback. An FFmpeg decoder verifies the transition from a sleeping card to animated video and back. The self-waking scenario attaches to two source sessions across an outage with zero wake commands. The two-reader soak checks 100 cycles with no reconnects or additional wakes. This evidence covers the software path only.

| Simulated recorder | Simulated source | Passive snapshots | Live video trigger | Explicit viewer request |
| --- | --- | --- | --- | --- |
| Passive | Remote wake | No wake | Motion | Denied |
| Passive | Self-wake only | No wake | Source announces availability | Denied |
| Demand enabled | Remote wake | No wake | Motion or authorized session | Bounded by lease |
| Demand enabled | Self-wake only | No wake | Source announces availability | Unsupported |

Run `go run ./cmd/rosetta simulate` to exercise both recorder roles and source types. [Core tests](../proxy_test.go) and [failure tests](../reliability_test.go) cover edge cases such as contention, deadlines and replay.

## Updating the matrix

Keep one row per recorder and camera platform. Use an endnote for setup restrictions and link to the relevant result here. Keep version numbers, models and individual test runs on this page.

When reporting a result, include the test date, Rosetta Cam version, container variant, adapter version, camera and hub models, firmware, recorder and app versions. Describe the observed outcome and any settings needed to reproduce it. Remove credentials, serial numbers and other identifying details. Preserve previous results when adding new ones.

Mark a recorder feature **Yes** only after verifying it on the actual pairing. Check live video, motion alerts, video on motion and playback separately. Use **Unverified** if the result is unknown and **No** if Rosetta Cam doesn’t offer the feature.

### Recorder wake tests

The application currently leaves recorder requests passive. The library and simulator also support timed requests for testing. Only mark wake from the recorder app as supported after proving all three steps on the same pairing.

1. A deliberate app view produces the correct recorder signal and passes the [negative controls](architecture.md#recorder-trigger-evidence).
2. The camera accepts remote wake, and live frames reach the correct NVR view while the recorder stays connected.
3. Closing the view or losing the client releases demand within the documented bound. Other active viewers and motion holds continue to work.

Keep wake from the recorder app unsupported whenever Rosetta Cam disables the trigger. Never infer support from a simulator, a different recorder client or an upstream project.
