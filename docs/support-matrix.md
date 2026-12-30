# Support matrix

[App features](#app-features) · [Camera platforms](#camera-platforms) · [Recorder compatibility](#recorder-compatibility)

## App features

| Category | Support |
| --- | --- |
| Video | [Multiple resolutions](configuration.md#stream-qualities-and-main-stream) and [variable frame rates](configuration.md#dynamic-timing-per-camera) over RTSP[^timing] |
| Audio | Unsupported, including two-way talk |
| Motion | ONVIF alerts and [video on motion](configuration.md#motion-video-duration) |
| Live view | Follow a live session started in a supported camera app |
| Snapshots | Still images and [scheduled background updates](configuration.md#scheduled-background-refresh) |
| Multiple cameras | [Separate ONVIF cameras](configuration.md#onvif-devices) in one container[^addresses] |

## Camera platforms

**Limited** means support depends on the camera or its settings. See the numbered notes for exceptions.

| Feature | Eufy | Simulator |
| --- | :---: | :---: |
| Motion alerts | Yes | Yes |
| Start video on motion | Yes | Limited[^sim] |
| Follow live view in the camera app | Limited[^app] | No |
| Choose the camera’s native stream quality | No | Limited[^quality] |
| Scheduled snapshots | Yes[^snapshots] | Limited[^sim] |

## Recorder compatibility

**Waking a camera from the recorder app is unsupported for all pairings.** This applies to both live view and snapshot requests.

**Yes** means the feature was verified for that pairing. **Unverified** means the result is unknown. Receiving a motion alert doesn’t guarantee the recorder captured the video.

| Recorder | Camera platform | Live video | Motion alerts | Video on motion | Playback |
| --- | --- | :---: | :---: | :---: | :---: |
| UniFi Protect | Eufy[^hardware] | Yes | Yes | Unverified | Unverified |
| UniFi Protect | Simulator | Yes | Yes | Yes | Yes[^replay] |
| Frigate | Eufy | Unverified | Unverified | Unverified | Unverified |
| Frigate | Simulator | Unverified | Unverified | Unverified | Unverified |

Other camera brands are unsupported. Other recorders are unverified.

[Compatibility test results](compatibility-tests.md) · [How to report a result](compatibility-tests.md#updating-the-matrix)

[^timing]: [Variable frame rates](compatibility-tests.md#variable-frame-rate) depend on the recorder. The default setting requires a request from every viewer of the stream.
[^addresses]: [Multiple cameras on one IP](protect.md#more-cameras-in-the-same-container) work in local tests. Neither listed recorder has been verified with that setup.
[^sim]: Simulated cameras configured to wake themselves can report motion but can’t be woken for video or scheduled snapshots.
[^app]: [Following live view](eufy.md#follow-eufy-live-view) is off by default and needs a hub that reports viewer counts for each camera. See the [tested setup](compatibility-tests.md#following-live-view-in-the-camera-app).
[^quality]: Only the H.264 and H.265 simulators offer multiple input qualities. Rosetta Cam can still create several output resolutions from one input on either platform.
[^snapshots]: Eufy uses a brief private video session to refresh the blurred background. The [adapter test](../adapters/camera/eufy/integration_test.go) uses simulated hardware.
[^hardware]: [The tested setup](compatibility-tests.md#camera-and-recorder-tests) confirmed adoption, two streams, app live view and a motion alert in Protect. Standalone cameras and alarm clearing remain unverified.
[^replay]: Protect replayed a simulated event with variable frame rates forced on. Recording through an outage and motion-only recording remain unverified.
