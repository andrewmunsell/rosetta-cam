# Deployment and delivery

[Getting started](../README.md#getting-started) · [Proposal](proposal.md) · [Support matrix](support-matrix.md) · [Architecture and security](architecture.md)

The [container workflow](../.github/workflows/images.yml) builds the current [Dockerfile](../Dockerfile). For a real camera, use the [Docker, Compose and Kubernetes account examples](account-files.md). The [virtual camera trial](protect.md) and [offline self-check](development.md#run-the-offline-self-check) work without a camera account. The later sections describe the planned production interface.

## One container for every platform combination

Select one image by hardware. Both images contain the Go daemon and CLI, ONVIF/RTSP services, FFmpeg, all supported camera and recorder workers and their production runtimes. Additional cameras, accounts and integrations are configuration changes. The installer never asks the user to deploy another process separately.

| Image under `ghcr.io/andrewmunsell/` | Platforms | Media backend |
| --- | --- | --- |
| `rosetta-cam:latest` | Linux AMD64 and ARM64 | Software FFmpeg with libx264 |
| `rosetta-cam:intel-latest` | Linux AMD64 | Includes the Intel media driver and VA-API tools. Select [Intel acceleration](media.md#intel-preview) in YAML and pass the render device. |

Both variants include the same adapters. Docker resolves the platform from the image index. Unused SDKs occupy disk space but stay unloaded.

## Container publishing

The [Actions runs](https://github.com/andrewmunsell/rosetta-cam/actions/workflows/images.yml) use native Linux runners. Every platform runs the Dockerfile's media, Eufy and Go tests. Each exported OCI archive then runs the offline simulator as a non-root user. This verifies packaging and software operation. Physical GPU qualification requires an [Intel host](media.md#intel-preview).

| Trigger | CPU tags | Intel tags |
| --- | --- | --- |
| Pull request or manual run on a feature branch | Build and test only | Build and test only |
| Push to `main` or manual run on `main` | `sha-<full-commit>`, `latest` | `intel-sha-<full-commit>`, `intel-latest` |
| Version tag such as `v1.2.3` | `1.2.3` | `intel-1.2.3` |

Build jobs have read-only repository permissions. After all three builds pass, the publisher uses the workflow token to upload the tested archives to [GHCR](https://github.com/andrewmunsell/rosetta-cam/pkgs/container/rosetta-cam) with their SBOMs and provenance. It checks both platform lists, reports their digests in the job summary and moves the rolling tags only for the current head of `main`. For reproducible deployment, use `ghcr.io/andrewmunsell/rosetta-cam@sha256:<digest>`.

To release, wait for a successful publication of the chosen commit and push a stable Git tag in `vMAJOR.MINOR.PATCH` form on that commit. The release job looks up both commit tags before promoting either image. It reuses the existing indexes without rebuilding or changing the rolling tags. The version above is an example.

## Planned manual Docker setup

The planned first-run flow uses one Linux container throughout setup, pairing, operation and recovery. Set `RC_IMAGE` to a verified image digest and `RC_IP` to an assigned LAN address. The image prepares its mount points for the non-root user so new [Docker named volumes](https://docs.docker.com/engine/storage/volumes/) can be initialized without a helper container.

```sh
docker run -d --name rc --restart unless-stopped \
  --user 10001:10001 --read-only --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /run/rosetta:uid=10001,mode=0700 \
  -v rc-config:/etc/rosetta -v rc-state:/var/lib/rosetta -v rc-keys:/run/keys \
  -p "$RC_IP:8443:8443/tcp" -p "$RC_IP:8554:8554/tcp" \
  "$RC_IMAGE" run

docker exec -it rc rosetta init --advertise "$RC_IP"
docker exec -it rc rosetta pair garden-hub
docker exec rc rosetta doctor
```

On empty storage the daemon waits in local setup mode with network listeners closed. The initializer prompts for the enabled adapters, instance names such as `garden-hub`, virtual camera aliases, credentials and TLS settings. Pairing handles challenges interactively and binds selected hardware to aliases. The daemon validates configuration and activates the listeners with authentication enabled. Commands use its private control socket. Never expose a setup port.

Generate secrets once in a restricted key volume separate from encrypted state. Back them up separately. Support pre-provisioned read-only keys and configuration for managed deployments. Store pairing sessions and device mappings in encrypted state. When a key is missing for existing state, stop and request recovery. Never silently regenerate it.

Use `docker exec rc rosetta wake yard --for 60s` for an explicit wake on a capable camera. The doctor command uses passive checks unless a live test is requested. A new integration uses the same CLI and configuration in the running container. Changing published Docker ports may require replacing that container with its existing volumes.

## Configuration

The [current configuration](configuration.md) supports YAML, offline validation, simulation and [Eufy pairing and motion video](eufy.md). The following production design adds a generated JSON Schema and vendor-specific fields. An adapter type resolves to a bundled worker. Keep credentials in separate files. Device identifiers may live in camera YAML or a separate mapping file. The following excerpt omits generated identities and TLS settings.

```yaml
apiVersion: rosettacam/v1
media:
  acceleration: {backend: software}
sources:
  garden-hub:
    type: eufy
cameras:
  yard:
    source: garden-hub
    alias: rear
    policy: { motionHold: 30s, maxLive: 120s }
recorders:
  standard:
    type: onvif
    cameras:
      yard:
        advertisedHost: 192.0.2.30
        onvifPort: 8443
        rtspPort: 8554
        credentialsFile: /run/keys/nvr/yard
```

Manual unicast adoption is the portable default. For recorders requiring unique addresses, bind each host IP to distinct internal listeners in the same container and advertise the external ports. Use separate stable service IPs in Kubernetes. Offer WS-Discovery only on networks that pass UDP multicast on port 3702. Test host networking or a dedicated LAN interface separately. Check vendor P2P reachability as well as NVR access to the proxy.

## Kubernetes

The [current Kustomize example](account-files.md#kubernetes-and-gitops) supports unattended login. The following Helm features are planned.

- Publish one Helm chart with a single-replica Deployment using Recreate and exactly one application container. No adapter sidecars, init containers or pairing Jobs. Use a single PVC with separate per-instance state directories, an exclusive state lock, graceful lease release and memory-backed `emptyDir` for runtime sockets.
- Supply non-secret settings through a ConfigMap and keys from existing Secrets or a CSI provider. Generate keys once outside Helm. Never embed credentials in values or generate new keys on upgrade. Disable automatic service account token mounting. Pair using `kubectl exec -it deploy/rosetta-cam -- rosetta pair garden-hub` in the existing Pod. With read-only configuration, save the resulting account binding on the PVC. Follow [Kubernetes Secret guidance](https://kubernetes.io/docs/concepts/security/secrets-good-practices/).
- Configure stable Service addresses and matching advertised ports per virtual camera where required. All Services select the same Pod. Restrict ingress to recorder networks and egress to required destinations.
- Use local exec probes. Liveness checks the daemon and readiness checks virtual camera services. Maintain the setup process during pairing. Surface upstream outages separately so an unavailable vendor does not remove the sleeping stream. Report wake causes, leased seconds, denied wakes, first-frame delay, queue drops, encoder backend and worker health.

## Intel acceleration

The [Intel preview](media.md#intel-preview) implements hardware decode, scaling and H.264 encoding with [VA-API](https://github.com/intel/media-driver). Qualify on physical hardware before claiming support. Confirm stable timing and measure GPU use during real video and preview requests.

On [Docker](https://docs.docker.com/engine/containers/run/) pass only the selected render node, for example `--device /dev/dri/renderD128 --group-add <render-gid>`, to the Intel container. On Kubernetes request the resource advertised by the [Intel GPU plugin](https://github.com/intel/intel-device-plugins-for-kubernetes/blob/main/cmd/gpu_plugin/README.md), such as `gpu.intel.com/i915` or `gpu.intel.com/xe`. Never mount the entire host device tree.

Use strict `intel` mode and verify that each input decodes on hardware. Test fallback separately. Compare idle and live CPU, GPU utilization, memory, latency and stream continuity at 1, 4, 8 and 16 simulated cameras. Document the host generation, kernel, driver and sustainable load.

## Publishing and licensing

The following release goals extend the [current container workflow](#container-publishing). Include the MIT license for original code, contribution guide, security disclosure policy, support matrix and third-party notices from the first public release.

**Dependencies.** Commit Go checksums and one independent lockfile per adapter. Run `go mod verify`, immutable Go builds and `npm ci` in the Eufy directory. Use multi-stage image builds with isolated build contexts, pinned base digests and reviewed install scripts. Copy only production dependencies. Assemble every approved worker into each final variant. Check the SBOM against the catalog and scan even inactive dependencies. Prove the Go module has no vendor SDK imports. Test that disabled workers never start, load an SDK, read credentials or initiate network activity. Automate scoped update PRs with Renovate and rerun contract tests on every SDK update.

**Distribution review.** Preserve Apache-2.0 notices for the [Eufy SDK](https://github.com/mega-yfue/eufy-sdk) and license information for every shipped component. The native worker links to [FFmpeg libraries](https://ffmpeg.org/legal.html) built with libx264. Include the linked worker and libraries in the distribution review. Record exact build flags, publish corresponding source and build scripts alongside applicable binaries, exclude nonredistributable builds and review Intel driver packages and codec considerations before publishing. The MIT designation applies to Rosetta Cam's original source.

| Trigger | Workflow and gates | Output |
| --- | --- | --- |
| Pull request | Read-only hosted jobs. Format, lint, race tests, unit tests, protobuf compatibility, fake adapter cross-tests, secret scanning, vulnerability and license checks, image smoke tests, Helm lint and kind install. | Test results and synthetic diagnostics only. |
| Reviewed main commit | Build once with Buildx, run integration tests against exact image digests, scan each platform, generate [SBOM and provenance](https://docs.docker.com/build/metadata/attestations/) and record all digests. | Candidate images tagged by commit SHA. |
| Candidate qualification | An isolated lab pulls approved digests. Exercise real Eufy, NVR and Intel hardware. Never run arbitrary PR code with device credentials. | Redacted compatibility report tied to commit and digests. |
| Protected SemVer release | Verify the tagged commit and qualification results. Promote the tested image manifests without rebuilding. Package and test a digest-pinned [OCI Helm chart](https://helm.sh/docs/topics/registries/). Sign images, chart and checksums with [keyless Cosign](https://docs.sigstore.dev/cosign/signing/signing_with_containers/). | Public Go module tag, API descriptors, GHCR images, chart, source bundles and GitHub Release. |
| Scheduled | Rescan published digests, check dependencies and exercise synthetic soak tests. | Security fixes via a new patch release. Never replace published version tags. |

Pin actions to reviewed revisions, minimize token permissions and reserve package writes and short-lived OIDC credentials for trusted jobs. Follow [GitHub Actions security guidance](https://docs.github.com/en/actions/reference/security/secure-use). Verify signatures against the expected repository, workflow and issuer from a clean environment. Smoke-test an anonymous pull, `go get` and chart installation. Include a link to the previous signed release and state migration instructions in the rollback guide. Back up encrypted state before upgrades and test restore before changing its format.

## Release checks for packaging and compatibility

1. From empty volumes, test the documented single Docker run, interactive setup, pairing, restart and recovery. Validate exactly one Compose service and one application container in rendered Helm manifests. Reject extra adapter services and setup containers.
2. In the same running instance exercise multiple simulated camera protocols and recorder adapters concurrently, then crash one worker. Verify unrelated streams continue, disabled workers remain absent and shutdown leaves no orphan processes. Run both image variants with the same configuration and compare their adapter catalogs.
3. Publish the [NVR × camera platform support matrix](support-matrix.md) with each release. Check for missing combinations and blank feature cells. Require evidence for every supported claim and an explicit **Unsupported** entry for unavailable app wake. Keep hardware results separate from simulator results.

## Milestones and exit criteria

| Stage | Deliverable | Exit test |
| --- | --- | --- |
| 0 · Feasibility | Eufy pairing and live feed, synthetic continuous video, passive recorder traffic baseline | Measure push-to-video delay and actual shutdown. Verify that recorder traffic cannot trigger vendor wake. Keep recorder demand confined to simulator tests. |
| 1 · Library | Shared model, two adapter contracts, policy engine, fake clock and simulator kit | Cross a remotely wakeable and a self-waking source with two recorder clients. Verify no vendor imports, no double pulls, no stale renewals and no cross-camera frames. |
| 2 · Virtual cameras | CPU media, authenticated ONVIF/RTSP and events | Run 100 sleep/live cycles with two readers and zero reconnects on normal switches. Verify alarm clear, failed wake, adapter restart, invalid XML, unauthorized access and slow readers. |
| 3 · Eufy alpha | Pairing, encrypted persistence, manual Docker and Compose | Test restore, key rotation, lost network, simultaneous motion and a 24-hour passive NVR soak with zero unintended stream starts. |
| 4 · Interoperability | Real ONVIF recorder tests, Intel and Helm | Record two distinct cameras, check for zero wakes on app opens, previews, playback and recorder reconnects, qualify hardware and test cluster restart, upgrade and rollback. Mark unverified capabilities explicitly. |
| 5 · Public release | Versioned library, signed artifacts and deployment guides | A clean host installs by digest without development tools. A separate consumer builds the Go example and verifies a third-party adapter against the test kit. |
