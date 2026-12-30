# Try Rosetta Cam with UniFi Protect

[Getting started](../README.md#getting-started) · [YAML reference](configuration.md) · [Compatibility](support-matrix.md)

The [sample](../examples/protect.yaml) runs one simulated yard camera continuously. Its schedule supplies motion, live video, an outage and recovery. No vendor account, camera hardware or simulator commands are needed.

Protect 7.4.119 on a UNVR successfully adopted the simulator and showed live video and basic motion events. Continuous playback across outages and motion-only recording remain unverified. Native app live-view wake is unsupported.

## Verified motion events

In **Find Anything**, choose **Basic** or **All**. The simulator sends motion alarms, which the Smart-only view excludes. The device list also shows the time of the last event.

On December 29, 2026, we tested the CPU image with the yard scenario on a UNVR running UniFi OS 6.1.7 and Protect 7.4.119. With an empty `MessageContentFilterDialect`, Protect called `GetEventProperties` once and never subscribed. Advertising the ONVIF `ItemFilter` URI in that field alone restored `CreatePullPointSubscription` and `PullMessages`. Protect used Media2, received alternating true and false `VideoSource/MotionAlarm` notifications for three observed cycles and displayed recent events in Basic. This test covers the single motion topic and unfiltered subscription. Arbitrary client-supplied filter expressions are not evaluated.

For cameras adopted with the earlier build, try a fresh adoption if events remain missing. In this test a video reconnect alone did not repeat discovery. Choose the archive option when removing the simulated camera to preserve existing recordings.

## Start one container

Use a trusted recorder network. HTTP and RTSP authenticate clients but carry unencrypted traffic. Limit the published ports to the recorder using your network firewall. Use a dedicated password and keep the camera host and recorder clocks synchronized.

You’ll need Docker, OpenSSL and the [sample YAML file](../examples/protect.yaml). Run the commands from the repository root as a non-root user. If you downloaded just the YAML, run them in its directory and change `examples/protect.yaml` to `protect.yaml`.

Set `RC_IP` to an IPv4 address **already assigned to the Docker host** that the recorder can reach. Use `127.0.0.1` for a test on the same machine. The example address is reserved for documentation. Check that TCP ports 8080 and 8554 are free.

```sh
export RC_IP=192.0.2.10  # replace before running
export RC_DIR="$HOME/.config/rosetta-demo"
mkdir -p "$RC_DIR"
chmod 700 "$RC_DIR"
sed "s/192\.0\.2\.10/$RC_IP/" examples/protect.yaml > "$RC_DIR/protect.yaml"
(umask 077; set -C; openssl rand -hex 16 > "$RC_DIR/yard.password")
docker run --rm --name rosetta-demo --read-only \
  --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges \
  -v "$RC_DIR:/config:ro" -e ROSETTA_CAM_CONFIG=/config/protect.yaml \
  -p "$RC_IP:8080:8080/tcp" -p "$RC_IP:8554:8554/tcp" \
  ghcr.io/andrewmunsell/rosetta-cam:latest run
```

Generate the password once. The command refuses to overwrite it. The image defaults to UID 10001. The user override lets the process read the owner-only bind mount. Keep the files separate from your source checkout and container image. On restart, reuse the same configuration and credentials.

For a local Go build, follow the [native build instructions](media.md#development-and-verification), including the PATH setting, then use `ROSETTA_CAM_CONFIG="$RC_DIR/protect.yaml" go run ./cmd/rosetta run`. For a host process, replace `listenHost: 0.0.0.0` with the specific LAN IP to restrict the listeners. For details on compiling and testing the image yourself, see the [developer guide](development.md#run-the-offline-self-check).

## Check connectivity

From a machine with access to the camera, request the current JPEG. curl prompts for the password in `yard.password`. A successful request returns an image without waking the source.

```sh
curl --fail --digest --user rosetta "http://$RC_IP:8080/snapshot.jpg" -o yard.jpg
```

Use an RTSP player that prompts for credentials with TCP transport and `rtsp://<host-ip>:8554/yard`. The sample explicitly selects video-only H.264 Baseline at 1280×720 and 10 fps. Snapshots of the status cards match the profile resolution. Compressed live sources generate 480×270 JPEG previews on demand. The server returns URLs without credentials.

## Adopt the virtual camera

Use the ports from your configuration. The simulator uses ONVIF port `8080` and video port `8554`. The [Eufy example](../examples/eufy.yaml) uses `8081` and `8555` instead.

1. In Protect, enable **Settings → System → Discover Third-Party Cameras**. Open **UniFi Devices**. [Ubiquiti's guide](https://help.ui.com/hc/en-us/articles/26301104828439-Third-Party-Cameras-in-UniFi-Protect) describes the discovery and adoption controls.
2. The Docker example uses manual adoption. Choose **Advanced Adoption** and enter the Docker host address and ONVIF port, for example `192.0.2.10:8080`. The ONVIF device service is `http://<host-ip>:8080/onvif/device_service`. Use the **ONVIF port** here. If your version only accepts an IP address, use a free external port 80 with `-p "$RC_IP:80:8080/tcp"` and set `advertisedOnvifPort: 80` under `onvif`.
3. Enter username `rosetta` and the password from `yard.password`. Check live view, recorded playback and motion history separately. Record the Protect version and the observed results for the [support matrix](support-matrix.md).
4. To test discovery on a multicast-capable LAN, set `discoveryInterface` to the interface name visible to Rosetta Cam. Permit WS-Discovery on UDP 3702. For Linux host networking remove the Docker port mappings, use `--network host`, and bind the TCP listeners to the host's camera IP. The service responds to Probe and Resolve requests. Ordinary Docker port publishing alone does not provide multicast discovery.

### Verify high and low streams

Open **UniFi Devices → camera → Settings → Recording Manager → Recording Quality**. For a camera with [two profiles](configuration.md#stream-qualities-and-main-stream), look for **High Quality Stream** and **Low Quality Stream**. The camera overview can show just the recording resolution.

If you added a profile after adoption and only High appears, try removing and re-adopting that virtual camera. Select **Archive them on the Playback and Find Anything page** to keep recordings. Note the camera settings first. On Protect 7.4.119, reconnecting the existing device opened only the old main stream. After re-adoption Protect requested both profiles over Media2, opened both RTSP paths and displayed the following pair.

| Recording Quality | Profile | Resolution | RTSP path |
| --- | --- | --- | --- |
| High | `detail` (main) | 1280×720 | `/yard` |
| Low | `preview` | 640×360 | `/yard/preview` |

For diagnostics, set `ROSETTA_CAM_TRACE_PROFILES=1` on the Rosetta Cam container and filter its logs for `profile trace`. This logs authenticated profile selections and RTSP setup paths. A profile listing alone does not confirm playback. Check for a separate `RTSP SETUP` for each path. The trace is off by default.

### Lower the frame rate while asleep

Choose the [live rate per stream](configuration.md#frame-rate-per-stream) separately. With `fps: auto`, look for `measuredFPS` in the log when Rosetta first receives enough video. This can happen during a private scheduled refresh, even while Protect shows the sleeping card. If the rate differs from the initial 10 fps, the affected profile reconnects once. Protect reconnected automatically in the Yard test. A numeric `fps` avoids this initial interruption.

On our [tested UNVR](compatibility-tests.md#variable-frame-rate), Protect could play and record the variable frame rate but did not request it. To enable it, add `dynamicTiming: always` under `cameras.yard` in the YAML and restart Rosetta. Check both live view and playback through a motion event. This affects all readers on this camera. Remove the setting to return to automatic selection, or choose `never` to require fixed timing.

The trace's `dynamicFPS` flag shows the authenticated reader's request. It can remain `false` when the [camera policy](configuration.md#dynamic-timing-per-camera) is `always`. The startup log shows the configured policy.

### Expected 30-second loop

Offsets start when the encoder has produced its first keyframe. Allow for encoder and player buffering.

| Offset | Picture | ONVIF motion state |
| --- | --- | --- |
| 0 s | Camera sleeping | Clear |
| 5 s | Waking camera | Active |
| About 5.8 s | Animated harbor | Active |
| 13 s | Harbor continues during the motion hold | Clear |
| About 17 s | Camera sleeping | Clear |
| 22 s | Unavailable | Clear |
| 25 s | Camera sleeping | Clear |

The RTSP connection and profile stay the same throughout. Opening another viewer does not issue a wake. The built-in `log` recorder prints each transition. Stop with Ctrl-C to see wake and attachment counts.

If adoption fails, confirm that the URLs logged at startup are reachable from the NVR and both TCP ports are open. Check clock skew and credential file permissions. A working snapshot verifies HTTP access only. Check RTSP independently and record any missing alarm events separately from video failures. Never include secrets, authentication headers or credential-bearing URLs in reports.

## More cameras in the same container

Use one virtual device per camera. The [mixed example](../examples/multi-camera.yaml) exposes a paired Eufy camera and a simulator on the same IP from one process. Both have separate identities, credentials, subscriptions and video streams. Replace the simulator with another Eufy binding using a different alias to share the same account connection. Pair again to assign the new alias. Each additional device needs a separate password file and two unused TCP ports.

| Camera | ONVIF | RTSP |
| --- | --- | --- |
| Yard | `192.0.2.10:8080` | `rtsp://192.0.2.10:8554/yard` |
| Gate | `192.0.2.10:8081` | `rtsp://192.0.2.10:8555/gate` |

For the [Eufy Docker instructions](eufy.md#pair-in-docker), use the mixed example as the input to `sed`, also generate `gate.password`, and publish all four ports with `-p "$RC_IP:8080:8080" -p "$RC_IP:8554:8554" -p "$RC_IP:8081:8081" -p "$RC_IP:8555:8555"`. Adopt each ONVIF endpoint separately on recorders that support this arrangement.

The [two-camera loopback test](../virtualcam/multicam_test.go) verifies simultaneous decoding and isolated identities, credentials and motion alarms. **Two cameras on one IP remain unverified in Protect.** A [community integration](https://github.com/krasnoukhov/hassio-rtsp-onvif) reports merging on Protect 7.3.70. Test with disposable identities before relying on port separation in an NVR. If a recorder requires unique IPs, the same proxy can advertise different addresses per camera.

For example, if the host already owns a second address, publish it into the same container with `-p 192.0.2.11:8080:8081/tcp -p 192.0.2.11:8554:8555/tcp`. Configure the second device with `advertisedHost: 192.0.2.11`, `onvifPort: 8081`, `rtspPort: 8555`, `advertisedOnvifPort: 8080` and `advertisedRtspPort: 8554`. Keep its password in a separate file.

For Kubernetes, run one replica with one container. Mount the YAML from a ConfigMap and the password files from a Secret. Set `ROSETTA_CAM_CONFIG` to the mounted YAML path. Expose each camera's TCP pair through a stable LAN-reachable Service address and match the advertised ports to the Service ports. Use manual adoption unless the pod interface has multicast connectivity.
