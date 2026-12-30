# NVR × camera platform support

[Quick start](../README.md) · [Proposal](proposal.md) · [How to deploy](delivery.md) · [Recorder trigger evidence](architecture.md#recorder-trigger-evidence)

**Virtual camera preview.** ONVIF and RTSP are available for simulated sources and the [Eufy event preview](eufy.md). Physical Eufy motion delivery to a recorder is unverified. All entries describe Rosetta Cam's scope, independent of features available in other software. Every supported pairing must work in **one container**, including mixed installations.

## Does opening the NVR app wake the camera?

**No. Live-view wake from the NVR app is unsupported in v1.** An ONVIF request, a snapshot or an RTSP reader always remains passive. Motion, source availability or explicitly authorized in-process demand can start video.

| NVR | Simulator | Eufy via HomeBase | Eufy standalone | Other camera platforms |
| --- | --- | --- | --- | --- |
| UniFi Protect | Unsupported | Unsupported | Unsupported | Unsupported |
| Frigate | Unsupported | Unsupported | Unsupported | Unsupported |
| Other NVRs | Unsupported | Unsupported | Unsupported | Unsupported |

UniFi Protect is the first recorder test target. The [Protect API review](architecture.md#recorder-trigger-evidence) did not establish a per-camera viewer signal. Rosetta Cam v1 includes no native app wake integration for any NVR. Frigate is listed to avoid confusion with the [separate Frigate bridge](https://github.com/ljlongwing/eufy-frigate-battery-bridge). Its behavior does not establish Rosetta Cam compatibility.

## Which features work together?

Read across one pairing. Motion video means the picture switches to live footage on a camera event. An ONVIF alarm means the NVR receives and clears the motion event. Either can succeed independently.

| NVR | Camera platform | Adoption | Continuous video | Motion video | ONVIF alarm | NVR live-view wake |
| --- | --- | --- | --- | --- | --- | --- |
| UniFi Protect 7.4.119 | [Simulator](protect.md#verified-motion-events) | Supported | Untested | Supported | Supported | **Unsupported** |
| Frigate | Simulator | Untested | Untested | Untested | Untested | **Unsupported** |
| UniFi Protect | Eufy via HomeBase | Untested | Untested | Unsupported | Untested | **Unsupported** |
| UniFi Protect | Eufy standalone | Untested | Untested | Unsupported | Untested | **Unsupported** |
| Frigate | Eufy via HomeBase | Untested | Untested | Unsupported | Untested | **Unsupported** |
| Frigate | Eufy standalone | Untested | Untested | Unsupported | Untested | **Unsupported** |

**Eufy field check, December 29, 2026.** With SDK 0.8.0 and the CPU image, a US account paired and restored its encrypted session, registered for push and connected. An existing Protect 7.4.119 virtual device was switched from the simulator to the selected Eufy source while retaining its identity. The same UNVR reconnected on both ports and received an ongoing RTSP byte stream. An independent client decoded the sleeping image, authenticated the snapshot and received an initial false alarm state. This checks reconnection. Fresh adoption, real motion arrival, timeline display and long-term recording still need separate verification. The worker uses cloud notification delivery, so this test establishes no direct LAN connection to a HomeBase.

The [SDK fixture](../adapters/camera/eufy/integration_test.go) verifies an alarm and clear over ONVIF without changing the image. The [two-camera test](../virtualcam/multicam_test.go) verifies separate endpoints on one IP in a single proxy. Multi-camera adoption on one IP remains **untested** for both Protect and Frigate. See [addressing options](protect.md#more-cameras-in-the-same-container).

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
