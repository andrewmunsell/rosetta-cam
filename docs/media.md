# Native video pipeline

Rosetta Cam presents one video-only H.264 Baseline track per [ONVIF profile](configuration.md#stream-qualities-and-main-stream). A camera can have multiple profiles. Each track has its own RTSP clock and serves all its readers. The [simulator](../examples/encoded.yaml) can feed JPEG, H.264 or H.265 into the same pipeline as an embedded camera adapter. The [Eufy adapter](eufy.md) uses compressed video for every configured camera. NVR live-view wake remains [unsupported](support-matrix.md).

## Try two cameras in one container

The [nine-second example](../examples/encoded.yaml) starts two loopback devices. Yard sends H.264 with a bright gray patch and Gate sends H.265 with a darker patch. Motion opens each source once. Both outputs return to the cached sleeping image. No network access, camera account or permanent passwords are needed.

```sh
docker build -t rosetta-cam:cpu .
RC_DIR=$(mktemp -d)
cp examples/encoded.yaml "$RC_DIR/"
(umask 077 && openssl rand -hex 16 > "$RC_DIR/yard.password" && openssl rand -hex 16 > "$RC_DIR/gate.password")
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --user "$(id -u):$(id -g)" -v "$RC_DIR:/config:ro" \
  rosetta-cam:cpu run -config /config/encoded.yaml
```

Look for one wake per camera in the final counts. The log reports source state. To check decoded pictures, run the [loopback tests](../virtualcam/encoded_test.go) with `make test`. For a long-running LAN trial use [the Protect guide](protect.md) and set `codec: h265` or `codec: h264` on the simulated camera. Keep the ONVIF and RTSP ports distinct for each device.

## Intel preview

The Intel target is for Linux amd64 with the iHD driver and a VA-API render node. **Physical Intel execution is unverified.** The image includes the software backend. Both images default to software. Select the backend in [YAML](configuration.md#media-settings). For a strict test replace the example's `media` section with the following.

```yaml
media:
  acceleration:
    backend: intel
    device: /dev/dri/renderD128
    fallback: disabled
  limits:
    maxConcurrentTranscodes: 2
```

On Linux, reuse the directory from the CPU example after editing its YAML. Use your render node's path and group.

```sh
docker build --platform linux/amd64 --target intel -t rosetta-cam:intel .
NODE=/dev/dri/renderD128
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
  --device "$NODE" --group-add "$(stat -c %g "$NODE")" \
  --user "$(id -u):$(id -g)" -v "$RC_DIR:/config:ro" \
  rosetta-cam:intel run -config /config/encoded.yaml
```

On Kubernetes use the same image, configuration and single application container. Request the Intel GPU resource advertised by the cluster's device plugin and grant the workload access to its assigned render node. Match the configured path to the device visible inside the Pod. See [deployment notes](delivery.md#intel-acceleration).

A successful startup tests slate encoding. It cannot establish whether a particular camera format decodes on the device. Verify both input codecs, live snapshots, resolution changes and stable playback on the target hardware. The strict test commands below require an actual device. Missing drivers or unsupported profiles must fail those checks.

## Source contract

Adapters with concurrent inputs can implement [`QualityCameraAdapter`](../adapter.go). List cached quality IDs in `Qualities` and emit frames tagged by input from `StreamQualities` within one wake and cancellation scope. The proxy requests the union of selected inputs once per camera. Each has independent keyframe tracking, sequence numbers and stall detection. A healthy input continues while another waits for a keyframe. A default-only request still calls `Stream`.

The YAML loader sets the binding's `Recorder.Qualities` to `device.Qualities()`. Do the same when constructing a [virtual camera](../virtualcam/config.go) directly in Go. The first input supplies the recorder's core snapshot. Each ONVIF profile has a separate decoded preview. Multiple outputs of one input share compressed packets but currently run separate decoders and encoders.

- Emit immutable [frames](../adapter.go) in decode order at the source's pace. Supply a JPEG or a video packet with an optional JPEG preview. JPEGs can be landscape, portrait or square, up to 1 MiB, 4096 pixels per edge and 9,437,184 pixels total. Include one complete Annex B picture per packet, up to 8 MiB and 256 NAL units. Length-prefixed AVCC and fragmented transport packets need reassembly in the adapter.
- Include SPS and PPS on H.264 IDR pictures. HEVC random access pictures require VPS, SPS and PPS. The core checks framing, derives keyframe status and assigns sequence numbers. A gap requires a fresh random access point. Motion edges may repeat a sequence number.
- Source PTS and DTS are optional metadata. The proxy owns the output clock. Dynamic playback can use bounded source time differences to smooth arrival jitter. A recorder can observe a live source before the first output picture decodes. The legacy JPEG capture recorder and core snapshots use the supplied JPEG or a generic live card for compressed sources. Authenticated ONVIF snapshots can request a decoded preview.
- Vendor processes opt into [media transport](../internal/worker/wire/worker.proto) separately. File descriptor 3 carries account events. File descriptor 4 carries session-scoped attach, wake, stop and end messages and raw compressed payloads with bounded protobuf headers. An event-only worker receives no media socket.

## Measuring the first live input

The proxy samples each input quality once, regardless of the number of readers or the [dynamic timing policy](configuration.md#dynamic-timing-per-camera). Motion, an external live view and a private video pull for a scheduled refresh all use the same [measurement code](../measure.go). Rosetta never opens a stream just for calibration.

A recorder implements [`MeasurementPreference.MeasureStream`](../adapter.go) to request `MeasureResolution`, `MeasureFrameRate` or both combined with `|`. The proxy combines requests per input and publishes the locked values in `Update.Measured`. Each output waits for `Ready` with its own request. A fixed profile sharing that input keeps its configured settings.

- **Frame rate** uses decode timestamps when supplied, then presentation timestamps or arrival intervals. The meter averages two consecutive sets of six intervals when they agree within 12.5% and rounds to the nearest whole fps. Identical JPEGs count as individual frames. Status cards and alarm updates contribute no samples.
- **Resolution** uses JPEG dimensions or the visible picture size in the H.264 or H.265 sequence parameter set. A preview accompanying compressed video is ignored. The meter retains the width and height of the largest picture by pixel count through the final frame of the sample. If FPS is fixed on every output, see the [resolution window](configuration.md#resolution-per-stream).
- **Interrupted samples** discard incomplete timing and size estimates together. A later session can try again. Locked measurements last until process exit.

Rosetta builds replacement status cards in the background. The native worker keeps its decoder and changes the encoder format in one operation. At the first independent picture with the new format, Rosetta updates ONVIF and restarts just that RTSP profile. Readers reconnect to the same URL. Unchanged profiles stay connected. Later source changes use the existing scaler and never trigger recalibration. The [RTSP tests](../virtualcam/dynamic_test.go) check this with fixed and dynamic timing.

## Automatic frame rate selection

With the default [per-camera policy](configuration.md#dynamic-timing-per-camera), the profile runs at its measured or configured frame rate until all readers request dynamic timing. The [RTSP server](../internal/rtsp/server.go) checks each successful authenticated `SETUP`. A client can explicitly request the following [Axis-style URL parameters](https://developer.axis.com/vapix/network-video/zipstream-technology/).

```text
rtsp://<host>:8554/yard?videozfpsmode=dynamic&videozminfps=1
```

The track's SETUP query must preserve both parameters. A minimum of `0` is also accepted. Missing, duplicated, malformed or conflicting Zipstream settings keep regular timing. This implements a narrow request convention. Rosetta does not emulate an Axis device or advertise Zipstream. No evidence shows that generic ONVIF clients automatically send these options.

Readers on the same profile share one H.264 stream. In `auto` mode an ordinary reader restores the normal cadence, and disconnecting it allows dynamic operation again. A reader on another profile has no effect. The `always` and `never` overrides ignore reader requests. No capture or additional encoder starts when a reader joins.

- Sleeping, waking and unavailable cards alternate between two cached keyframes, one per second. Card changes can send a fresh keyframe sooner. Motion and new frames are checked at the normal rate.
- Live video follows source updates up to the profile's measured or configured rate. Rosetta skips duplicate encoder ticks before encoding and consumes compressed reference pictures in order. It can hold one picture from a burst for the next tick. A stalled live input gets a heartbeat after a second while the camera state machine handles timeouts.
- The Eufy adapter uses differences between valid device timestamps, falling back to arrival intervals. The media pipeline bounds clock corrections to less than one output tick. Missing, reordered or discontinuous timestamps fall back to the local clock. For JPEG sources, each output tick takes the latest available picture.
- The output keeps a continuous 90 kHz RTP timeline. Dynamic mode starts on an independent frame with compatible H.264 timing. Incompatible encoder timing keeps regular output. Reduced frame count does not imply a proportional reduction in bandwidth. A full keyframe still travels each second.

[ONVIF streaming](https://www.onvif.org/specs/stream/ONVIF-Streaming-Spec.pdf) uses RTP. [H.264 timestamps](https://www.rfc-editor.org/rfc/rfc6184.html#section-5.1) can express uneven intervals. [SDP frame rate](https://www.rfc-editor.org/rfc/rfc8866.html#section-6.13) describes a maximum. Neither an advertised camera rate nor a successful RTSP session demonstrates a recorder's ability to replay timing changes. See the [recorder frame rate tests](compatibility-tests.md#variable-frame-rate).

## What runs while the camera sleeps

By default, two blocks inside the upper-right corner of the sleeping, waking and unavailable cards light up in turn. The bright block switches sides once per second at every supported frame rate. This shows that the recorder is receiving fresh video from Rosetta. The battery camera can still be asleep or offline. Live footage has no added indicator.

On startup the [cache](../internal/media/cache.go) draws both positions on the blue cards at each output resolution. One worker processes a batch of lossless PNG artwork and encodes a closed, one-second group of H.264 pictures per position. With [`activityIndicator: false`](configuration.md#activity-indicator-per-camera), the worker encodes a single version of each card without blocks. Fixed timing plays each group in full. At 1 fps, dynamic playback sends just the first keyframe of each group. Changes to the artwork or playback policy can send a keyframe immediately without resetting the alternating pattern. ONVIF snapshots use the cached JPEG for the current position. Rosetta draws the [camera name](configuration.md#camera-name-on-status-cards) once per card before encoding. Profiles can share these loops when their encoder settings, displayed names and activity indicator settings match. Each has its own playback position and RTP timestamps.

When live video ends, each profile takes one final picture from its decoder, including frames queued after the last output tick and reordered pictures held by the decoder. A usable snapshot can serve as a fallback. Rosetta [softens and dims the scene](../internal/picture/backdrop.go) once and draws the sleeping and waking overlays on that same background at the profile's resolution. The previous sleeping card can appear briefly while the selected encoder prepares both loops. Rosetta switches the pair together. Each starts with a keyframe. The unavailable card remains blue.

The [sleeping subtitle](configuration.md#sleeping-timestamp) uses the first sleeping update after live video, even when the decoder finishes later. Profiles sharing an input use the same transition time. Repeated updates, new viewers and unsuccessful wake attempts leave that time alone. Rosetta draws the subtitle once as part of the artwork for both H.264 and JPEG.

The [personalized loops and JPEGs](../internal/media/sleep.go) are private to one camera profile. A failed capture leaves the previous pair in place. If no picture has been captured, an observed sleep time can appear on blue. Restarting Rosetta clears the image and time. By default Rosetta makes no camera request to refresh a sleeping view. The encoder exits after preparing the loops and Go handles timing and packet delivery. ONVIF status snapshots match the requested profile resolution. Live snapshots keep the original size of JPEG inputs. For H.264 and H.265 inputs the worker supplies a 480×270 preview. Large JPEGs used for backgrounds are reduced to at most 640 pixels on the long edge before rendering.

An optional [scheduled refresh](configuration.md#scheduled-background-refresh) asks [`SnapshotCameraAdapter.CaptureSnapshot`](../adapter.go) for a fresh picture. Use a native still request when available. For a video pull on the default input, [`SnapshotFromStream`](../video.go) retains the first valid JPEG or self-contained keyframe. It stops there unless the frame rate still needs measurement. Extra sampling ends when the rate locks or after at most 13 seconds within the capture deadline. A short sample can still yield a usable picture. For named inputs, call `samples.Observe(quality, frame)` in source order during capture. It returns whether that input needs more samples. A native still ignores `samples`.

The scheduler never opens a stream on a failed capture. Adapters must exclude their own pulls from source availability and external viewer events. Only the mapped recorder’s [`BackgroundRenderer`](../adapter.go) receives the private frame. The virtual device decodes a compressed picture once, shares it across all profiles and runs the normal blur and card encoder for each output. Only measured stream metadata can enter the normal update queue. The private picture bypasses live playback and the live preview cache.

**Privacy.** A slight blur preserves scene detail. Anyone who can watch the stream or fetch a snapshot can still recognize the last view. Rosetta keeps this card in memory only. Recordings and snapshots retained by a recorder have their own lifecycle.

The [pipeline](../internal/media/pipeline.go) starts one [native worker](../native/media/worker.c) per active output. Its private pipes carry encoded data, clock ticks and optional snapshot requests. Camera credentials and raw pixel buffers stay out of these pipes. The first usable picture can start the worker between output ticks. Publication stays on the profile clock. The worker decodes every needed reference picture, scales only the latest picture for a tick and encodes H.264 with no B-frames. When a software frame already matches the output layout and color range, the encoder can share the decoder’s reference-counted planes. Each transition starts on an IDR with parameter sets. RTSP keeps the track and its 90 kHz timeline across transitions. An encoder change also refreshes the parameters for new readers.

| Backend | Decode and scaling | H.264 output |
| --- | --- | --- |
| Software | libavcodec and libswscale, aspect-preserving fit with black bars | libx264 |
| Intel | VA-API H.264 or HEVC decode, `scale_vaapi`, optional `pad_vaapi` on GPU surfaces | `h264_vaapi` |

The Intel path requires hardware frames from compressed video decode through encode. Automatic software filter conversion is disabled. For live compressed sources, authenticated preview requests share one 480×270 readback per second. At the end of live video, the worker uses the latest scaled surface when available and downsizes the final picture on the GPU before readback, to at most 640 pixels on the long edge. The CPU draws the blurred artwork once. The worker uploads the finished card and uses `h264_vaapi` for the cached loop. Software encoding can take over if configured in [media settings](configuration.md#media-settings).

Each pending input queue in the pipeline holds up to 64 packets or 16 MiB. Overflow and sequence gaps discard the broken prediction chain. An optional live transcode limit applies across devices in one configuration. When full, the device sends the unavailable card while waiting for capacity and a usable keyframe. This limit does not cap upstream camera pulls or preparation of distinct cache profiles.

A worker has three seconds to produce its first picture and two seconds to produce the next. A short delay can skip an output tick to preserve reference order. A failed live worker yields the unavailable card and can restart after one second at a fresh keyframe. With software fallback enabled, an Intel failure switches the pipeline to software for the rest of that run. Before the first successful picture, the worker can replay a bounded intact input sequence to avoid losing the initial keyframe. The RTSP session remains open.

## First picture timing

Set `ROSETTA_CAM_TRACE_PERFORMANCE=1` to log `perf output` when the first live picture reaches the publisher. The trace is off by default. Each line includes output size, backend and cumulative fallback and drop counts for that pipeline.

| Field | Interval |
| --- | --- |
| `source_ms` | Waking state through first usable input, including waits for hub capacity. A value of −1 means there was no waking update. |
| `admission_ms` | First usable input to worker admission |
| `encode_ms` | Worker startup through the first encoded picture |
| `publish_ms` | Encoded picture through the output clock and publish callback |

These intervals exclude recorder buffering and playback. [Eufy worker timings](eufy.md#camera-startup) start inside the source interval and use their own clock.

## Development and verification

Install Go 1.26+, a C11 compiler, Make, pkg-config, Python 3 and FFmpeg with libx264 and libx265. The native build uses the libavcodec, libavutil, libavfilter and libswscale development headers. Local development was tested with FFmpeg 8. Build and expose the helper for local ONVIF runs.

```sh
make media
export PATH="$PWD/native/media:$PATH"
make test
make load
```

`make test` builds the helper, checks the binary protocol, vets Go and runs the race suite. Two FFmpeg readers check motion and recovery on their original RTSP connections. The [Eufy integration tests](eufy.md#development-and-tests) also need the adapter’s Node dependencies. `make load` measures 1, 4, 8 and 16 sleeping or live pipelines at 720p and 10 fps with synthetic HEVC input. It excludes RTSP clients and the vendor transport. Treat the short measurement windows as regression checks. They do not establish production capacity.

```sh
ROSETTA_INTEL_TEST=/dev/dri/renderD128 make test
ROSETTA_INTEL_TEST=/dev/dri/renderD128 make load
```

The device variable adds strict physical-device cases to the native and encoded RTSP tests and selects Intel for load measurement. Ordinary software tests and missing-device tests still run.
