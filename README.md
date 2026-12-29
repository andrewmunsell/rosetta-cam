# Rosetta Cam

**Proposal · MIT-licensed open source · Two independent adapter interfaces**

Rosetta Cam will let an NVR treat a sleeping battery or solar camera like an always-connected ONVIF camera. The proxy will serve a static **Camera sleeping** image, attach to a self-waking source or request live video from a wake-capable source on motion or explicit demand, and return to the image when the wake period ends. The NVR keeps the same RTSP session throughout.

This repository currently contains the design and delivery plan. The package names, commands and release versions below are proposals.

[NVR × camera support matrix](docs/support-matrix.md) · [Architecture and security](docs/architecture.md) · [Deployment, releases and milestones](docs/delivery.md)

## What a user should experience

1. Start one Rosetta Cam container and enable the adapters you use. Pair a camera account or local hub, select cameras and give each a local name.
2. Add each virtual camera to an NVR using its advertised address and a generated local credential. The NVR never receives the Eufy login.
3. Leave the recorder connected all day. Routine recording, snapshots, discovery and health checks do not request a livestream.
4. When the vendor reports motion, the NVR gets an ONVIF alarm immediately. The video changes from **Camera sleeping** to **Waking camera** to live footage as soon as a frame decodes. If the camera cannot deliver, the stream says **Unavailable**.
5. For a camera that supports remote wake, run `rosetta wake yard --for 60s` to request live video for the existing recorder stream. A self-wake-only camera returns `unsupported` and stays asleep.

**NVR live-view wake is unsupported in v1**, including UniFi Protect. See the [feature table by NVR and camera platform](docs/support-matrix.md) for the distinction between automatic wake, motion video and timed manual wake.

## One container for every combination

Choose the CPU or Intel image once. It includes the proxy, media tools and all supported camera and recorder adapters. Add an account, brand or recorder through configuration. Pair it in the running container. Docker runs one container, Compose defines one service and Helm deploys one application container in one Pod. No separate adapter deployment, broker or media server is required.

The tradeoff is a larger image download. The supervisor starts only configured workers. A deployment without Eufy keeps its SDK unloaded. The Go library remains independent of vendor runtimes.

## Recommended design

**Write one adapter per protocol, never one per camera–NVR combination.** Camera adapters translate native commands, events and media. Recorder adapters translate client requests and handle event delivery. The core routes both through a stable virtual camera ID, checks permissions and battery policy, and shares one live source across clients.

```mermaid
flowchart LR
    C["Eufy camera or hub"] <--> A["Eufy camera adapter"]
    D["Other camera or hub"] <--> B["Other camera adapter"]
    A <-->|Events, media, commands| P["Core · camera IDs, policy, sessions and media"]
    B <--> P
    P <--> O["Built-in ONVIF and RTSP adapter"]
    O <-->|Requests, alarms and video| N["NVR"]
    P -->|Status and events| R["Optional recorder adapter"]
    R -->|Native event delivery| N
    V["Local CLI"] -->|Timed wake| P
```

For example, a local command requests a 60-second wake for `yard`. The core checks permissions, the battery budget and remote-wake capability before asking the assigned camera adapter for video. Every existing recorder sees the result on the same RTSP path. Replacing the camera brand changes one mapping.

| Deliverable | Choice | Reason |
| --- | --- | --- |
| Embeddable library and CLI | Go module with a small public API | Other projects can host the same camera lifecycle and ONVIF services without installing a brand SDK. |
| Virtual cameras | Go SOAP handlers and [gortsplib](https://github.com/bluenviron/gortsplib) | Own the advertised identity, alarm lifecycle and RTSP sessions independently of the vendor. |
| Video | Supervised FFmpeg processes, software or Intel VA-API | Keep the encoder alive while live sources come and go. One encode per camera serves all readers. |
| Bundled camera and recorder workers | Separate versioned Protobuf/gRPC services over private Unix sockets | Each integration can use its own language and dependency tree. A failed extension leaves the NVR stream up. |
| Eufy | TypeScript, Node.js LTS and [eufy-sdk](https://github.com/mega-yfue/eufy-sdk) | Use its push events, account session and encoded video directly, subject to a hardware trial. |
| Distribution | GitHub, GHCR, Docker Compose and an OCI Helm chart | Two complete image variants with identical adapter coverage. No runtime package installer. |

## First release

Target Linux, H.264 video, ONVIF motion alarms, manual adoption, timed CLI wake, software encoding and an independently tested Intel variant. Ship Eufy first. Exercise both adapter interfaces with simulators, including a camera that only self-wakes. Test standard ONVIF adoption, recording and alarms with UniFi Protect and a second independent client. No Protect-specific adapter is planned for this release. No mandatory broker, database, home automation platform or Rosetta Cam cloud.

Defer audio, talkback, PTZ, object detection, historical clip retrieval and multi-node failover. A static slate avoids retaining private images. A continuously recording NVR may still store that slate. Configure event recording if storage matters.

## What to prove first

| Risk | Experiment | Decision |
| --- | --- | --- |
| A brief event ends before video arrives | Measure motion notification, first decodable frame and first recorded frame separately. | Publish latency and missed-video rates. A motion alarm can survive a failed wake. There is no pre-roll from a sleeping source. |
| The integration drains batteries | Keep the NVR connected for a day, exercise snapshots and reconnects, and compare vendor stream starts and power behavior with a control period. | Block release on unsolicited live starts. Document any unavoidable setup or reconnect activity. |
| The NVR merges devices or ignores events | Adopt two virtual cameras, renew subscriptions, restart the proxy and record overlapping alarms. | Provide distinct advertised addresses and a tested network recipe per recorder. |
| Hardware encoding silently falls back | Run identical fixtures on CPU and Intel with strict hardware selection. | Publish Intel support only for tested combinations. |

## Reference projects and independence

Start with an empty codebase. Use [Eufy Frigate Battery Bridge](https://github.com/ljlongwing/eufy-frigate-battery-bridge) as evidence for keeping one encoder alive and measuring wake delay. Use [RTSP to ONVIF](https://github.com/krasnoukhov/hassio-rtsp-onvif) for PullPoint interoperability and Protect's reported per-IP behavior. Implement against the [ONVIF specifications](https://www.onvif.org/profiles/specifications/) and test against devices. No fork, upstream code import or dependency on either application.

The older [Eufy client](https://github.com/bropat/eufy-security-client) and [WebSocket wrapper](https://github.com/bropat/eufy-security-ws) both announce migration to the new SDK. Treat compatibility reports for the earlier stack as leads for testing. The new SDK is unofficial and depends on Eufy services. Its availability and device coverage are the largest external risks.

Publish original Rosetta Cam code under MIT. Third-party components retain their own licenses. The [release plan](docs/delivery.md#publishing-and-licensing) covers binaries, notices and source distribution.
